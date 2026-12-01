package payment

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"{{.ModulePath}}/internal/config"
	"{{.ModulePath}}/internal/model"
	"{{.ModulePath}}/internal/service"
)

const (
	creemAPI     = "https://api.creem.io"
	creemTestAPI = "https://test-api.creem.io"
)

type CreemProvider struct {
	cfg                 *config.Config
	subscriptionService *service.SubscriptionService
	client              *http.Client
	baseURL             string
}

func NewCreemProvider(cfg *config.Config, subscriptionService *service.SubscriptionService) *CreemProvider {
	baseURL := creemAPI
	if cfg.CreemSandboxMode {
		baseURL = creemTestAPI
		slog.Info("creem using test mode", "app_env", cfg.AppEnv)
	} else {
		slog.Info("creem using live mode", "app_env", cfg.AppEnv)
	}

	return &CreemProvider{
		cfg:                 cfg,
		subscriptionService: subscriptionService,
		client: &http.Client{
			Timeout: 10 * time.Second,
			// Never follow a redirect, so the API key stays on Creem's API host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		baseURL: baseURL,
	}
}

func (p *CreemProvider) Name() string {
	return model.ProviderCreem
}

func (p *CreemProvider) CreateCheckoutURL(workspaceID, workspaceSlug, planID, interval, customerEmail, customerName string) (string, error) {
	sub, err := p.subscriptionService.Subscription(workspaceID)
	if err != nil {
		return "", fmt.Errorf("failed to get subscription: %w", err)
	}

	productID := p.getCreemProductID(planID, interval)
	if productID == "" {
		return "", fmt.Errorf("no product configured for plan: %s (%s)", planID, interval)
	}
	// Creem does not say when a checkout expires, so reuse it for 48 hours.
	checkoutExpiresAt := time.Now().Add(48 * time.Hour)
	checkoutURL, attemptID, reused, err := p.subscriptionService.BeginCheckout(workspaceID, p.Name(), planID, interval, checkoutExpiresAt, checkoutExpiresAt.Add(checkoutWebhookGrace))
	if err != nil {
		return "", err
	}
	if reused {
		return checkoutURL, nil
	}

	body := map[string]any{
		"product_id":  productID,
		"request_id":  attemptID,
		"success_url": fmt.Sprintf("%s/app/%s/billing", p.cfg.AppURL, workspaceSlug),
		"customer":    map[string]string{"email": customerEmail},
		"metadata": map[string]string{
			"workspace_id":        workspaceID,
			"subscription_id":     sub.ID,
			"plan_id":             planID,
			"checkout_attempt_id": attemptID,
		},
	}
	var checkout struct {
		ID          string `json:"id"`
		CheckoutURL string `json:"checkout_url"`
	}
	status, err := p.request(http.MethodPost, "/v1/checkouts", body, &checkout)
	if err != nil {
		if status >= 400 && status < 500 {
			p.subscriptionService.RejectCheckout(workspaceID, attemptID)
		}
		return "", fmt.Errorf("failed to create checkout: %w", err)
	}
	if checkout.CheckoutURL == "" {
		return "", fmt.Errorf("checkout response has no URL")
	}

	if err := p.subscriptionService.FinishCheckout(workspaceID, attemptID, checkout.CheckoutURL, checkoutExpiresAt, checkoutExpiresAt.Add(checkoutWebhookGrace)); err != nil {
		return "", err
	}
	slog.Info("creem checkout created", "workspace_id", workspaceID, "plan_id", planID, "checkout_id", checkout.ID)
	return checkout.CheckoutURL, nil
}

func (p *CreemProvider) BillingManagementURL(workspaceID, workspaceSlug string) (string, error) {
	sub, err := p.subscriptionService.Subscription(workspaceID)
	if err != nil {
		return "", fmt.Errorf("failed to get subscription: %w", err)
	}

	if sub.ProviderCustomerID == nil || *sub.ProviderCustomerID == "" {
		return "", fmt.Errorf("no customer portal available for free subscriptions")
	}

	var portal struct {
		URL string `json:"customer_portal_link"`
	}
	if _, err := p.request(http.MethodPost, "/v1/customers/billing", map[string]string{"customer_id": *sub.ProviderCustomerID}, &portal); err != nil {
		return "", fmt.Errorf("failed to create customer portal link: %w", err)
	}
	if portal.URL == "" {
		return "", fmt.Errorf("customer portal response has no URL")
	}

	slog.Info("creem customer portal link created", "workspace_id", workspaceID)
	return portal.URL, nil
}

// request sends a request to the Creem API and decodes the JSON response.
// It returns the HTTP status so callers can tell a rejected request from an outage.
func (p *CreemProvider) request(method, path string, body, result any) (int, error) {
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		payload = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, p.baseURL+path, payload)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", p.cfg.CreemAPIKey)

	resp, err := p.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("creem returned HTTP %d", resp.StatusCode)
	}
	return resp.StatusCode, json.NewDecoder(resp.Body).Decode(result)
}

func (p *CreemProvider) HandleWebhook(payload []byte, headers http.Header) error {
	if p.cfg.CreemWebhookSecret == "" {
		return errors.New("invalid webhook signature: no webhook secret configured")
	}
	mac := hmac.New(sha256.New, []byte(p.cfg.CreemWebhookSecret))
	mac.Write(payload)
	signature, err := hex.DecodeString(headers.Get("creem-signature"))
	if err != nil || !hmac.Equal(signature, mac.Sum(nil)) {
		return errors.New("invalid webhook signature")
	}

	var event struct {
		ID     string          `json:"id"`
		Type   string          `json:"eventType"`
		Object json.RawMessage `json:"object"`
	}
	if err := json.Unmarshal(payload, &event); err != nil {
		return fmt.Errorf("failed to parse webhook: %w", err)
	}

	slog.Info("creem webhook received", "event_type", event.Type)

	// The webhook only says which subscription changed. Its current state comes from Creem.
	var object struct {
		ID           string            `json:"id"`
		Subscription creemRef          `json:"subscription"`
		Metadata     map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal(event.Object, &object); err != nil {
		return fmt.Errorf("failed to parse webhook object: %w", err)
	}

	switch {
	case event.Type == "checkout.completed":
		if object.Subscription.ID == "" {
			return nil
		}
		return p.syncSubscription(object.Subscription.ID, object.Metadata["workspace_id"], event.ID)
	case strings.HasPrefix(event.Type, "subscription."):
		return p.syncSubscription(object.ID, "", event.ID)
	default:
		return nil
	}
}

func (p *CreemProvider) syncSubscription(subscriptionID, workspaceID, eventID string) error {
	var subscription creemSubscription
	if _, err := p.request(http.MethodGet, "/v1/subscriptions?subscription_id="+url.QueryEscape(subscriptionID), nil, &subscription); err != nil {
		return fmt.Errorf("failed to get creem subscription: %w", err)
	}
	remote := p.providerSubscription(subscription)
	if remote.AccountID == "" {
		remote.AccountID = workspaceID
	}
	return p.subscriptionService.SyncProviderSubscription(p.Name(), remote, eventID)
}

// creemRef reads a reference that Creem sends either as an ID string or as an object.
type creemRef struct {
	ID       string `json:"id"`
	Price    int    `json:"price"`
	Currency string `json:"currency"`
}

func (r *creemRef) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		return json.Unmarshal(data, &r.ID)
	}
	type object creemRef
	return json.Unmarshal(data, (*object)(r))
}

type creemSubscription struct {
	ID               string            `json:"id"`
	Status           string            `json:"status"`
	Customer         creemRef          `json:"customer"`
	Product          creemRef          `json:"product"`
	CurrentPeriodEnd *time.Time        `json:"current_period_end_date"`
	Metadata         map[string]string `json:"metadata"`
	Items            []struct {
		ProductID string `json:"product_id"`
	} `json:"items"`
}

func (p *CreemProvider) providerSubscription(subscription creemSubscription) service.ProviderSubscription {
	// The subscription item follows plan changes, the product may still name the first product.
	productID := subscription.Product.ID
	if len(subscription.Items) > 0 && subscription.Items[0].ProductID != "" {
		productID = subscription.Items[0].ProductID
	}
	remote := service.ProviderSubscription{
		ID:               subscription.ID,
		CustomerID:       subscription.Customer.ID,
		AccountID:        subscription.Metadata["workspace_id"],
		Status:           p.mapCreemStatus(subscription.Status),
		CurrentPeriodEnd: subscription.CurrentPeriodEnd,
		Amount:           subscription.Product.Price,
		Currency:         subscription.Product.Currency,
		Ended:            subscription.Status == "canceled",
	}
	remote.PlanID, remote.Interval = p.getLocalPlan(productID)
	return remote
}

func (p *CreemProvider) mapCreemStatus(status string) string {
	switch status {
	case "active":
		return model.SubscriptionStatusActive
	case "trialing":
		return model.SubscriptionStatusTrialing
	case "past_due", "unpaid":
		return model.SubscriptionStatusPastDue
	case "scheduled_cancel":
		// Paid until current_period_end_date, then Creem cancels the subscription.
		return model.SubscriptionStatusCancelled
	default:
		return model.SubscriptionStatusInactive
	}
}

func (p *CreemProvider) getCreemProductID(planID, interval string) string {
	switch {
	case planID == model.SubscriptionPlanPro && interval == model.SubscriptionIntervalMonthly:
		return p.cfg.CreemProductIDProMonthly
	case planID == model.SubscriptionPlanPro && interval == model.SubscriptionIntervalYearly:
		return p.cfg.CreemProductIDProYearly
	case planID == model.SubscriptionPlanEnterprise && interval == model.SubscriptionIntervalMonthly:
		return p.cfg.CreemProductIDEnterpriseMonthly
	case planID == model.SubscriptionPlanEnterprise && interval == model.SubscriptionIntervalYearly:
		return p.cfg.CreemProductIDEnterpriseYearly
	default:
		return ""
	}
}

// getLocalPlan maps a Creem product to its plan and interval. Each plan and interval is its own Creem product.
func (p *CreemProvider) getLocalPlan(productID string) (planID, interval string) {
	switch productID {
	case "":
		return "", ""
	case p.cfg.CreemProductIDProMonthly:
		return model.SubscriptionPlanPro, model.SubscriptionIntervalMonthly
	case p.cfg.CreemProductIDProYearly:
		return model.SubscriptionPlanPro, model.SubscriptionIntervalYearly
	case p.cfg.CreemProductIDEnterpriseMonthly:
		return model.SubscriptionPlanEnterprise, model.SubscriptionIntervalMonthly
	case p.cfg.CreemProductIDEnterpriseYearly:
		return model.SubscriptionPlanEnterprise, model.SubscriptionIntervalYearly
	default:
		return "", ""
	}
}
