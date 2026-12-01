package payment

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"{{.ModulePath}}/internal/config"
	"{{.ModulePath}}/internal/model"
	"{{.ModulePath}}/internal/repository"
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

	request := map[string]any{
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
	status, err := p.post("/v1/checkouts", request, &checkout)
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
	if _, err := p.post("/v1/customers/billing", map[string]string{"customer_id": *sub.ProviderCustomerID}, &portal); err != nil {
		return "", fmt.Errorf("failed to create customer portal link: %w", err)
	}
	if portal.URL == "" {
		return "", fmt.Errorf("customer portal response has no URL")
	}

	slog.Info("creem customer portal link created", "workspace_id", workspaceID)
	return portal.URL, nil
}

// post sends a JSON request to the Creem API and decodes the JSON response.
// It returns the HTTP status so callers can tell a rejected request from an outage.
func (p *CreemProvider) post(path string, body, result any) (int, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequest(http.MethodPost, p.baseURL+path, bytes.NewReader(payload))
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

	switch event.Type {
	case "checkout.completed":
		return p.handleCheckoutCompleted(event.Object, event.ID)
	case "subscription.active", "subscription.paid", "subscription.trialing", "subscription.update",
		"subscription.scheduled_cancel", "subscription.past_due", "subscription.unpaid", "subscription.paused":
		return p.handleSubscriptionUpdated(event.Object, event.ID)
	case "subscription.canceled":
		return p.handleSubscriptionCanceled(event.Object, event.ID)
	default:
		slog.Warn("creem webhook unknown event type", "event_type", event.Type)
		return nil
	}
}

// creemRef reads a reference that Creem sends either as an ID string or as an object with an id.
type creemRef struct {
	ID string `json:"id"`
}

func (r *creemRef) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		return json.Unmarshal(data, &r.ID)
	}
	type object creemRef
	return json.Unmarshal(data, (*object)(r))
}

type creemSubscription struct {
	ID               string     `json:"id"`
	Status           string     `json:"status"`
	Customer         creemRef   `json:"customer"`
	Product          creemRef   `json:"product"`
	CurrentPeriodEnd *time.Time `json:"current_period_end_date"`
	Items            []struct {
		ProductID string `json:"product_id"`
	} `json:"items"`
	LastTransaction *struct {
		Amount   int    `json:"amount"`
		Currency string `json:"currency"`
	} `json:"last_transaction"`
}

// productID prefers the subscription item, which follows plan changes.
func (s creemSubscription) productID() string {
	if len(s.Items) > 0 && s.Items[0].ProductID != "" {
		return s.Items[0].ProductID
	}
	return s.Product.ID
}

func (p *CreemProvider) handleCheckoutCompleted(data json.RawMessage, providerEventID ...string) error {
	var checkout struct {
		Customer     creemRef           `json:"customer"`
		Subscription *creemSubscription `json:"subscription"`
		Order        struct {
			Amount   int    `json:"amount"`
			Currency string `json:"currency"`
		} `json:"order"`
		Metadata map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal(data, &checkout); err != nil {
		return fmt.Errorf("failed to parse checkout: %w", err)
	}
	if checkout.Subscription == nil {
		slog.Warn("creem checkout has no subscription, skipping")
		return nil
	}

	workspaceID := checkout.Metadata["workspace_id"]
	if workspaceID == "" {
		slog.Warn("creem checkout has no workspace_id in metadata, skipping")
		return nil
	}

	sub, err := p.subscriptionService.Subscription(workspaceID)
	if err != nil {
		return fmt.Errorf("failed to get subscription: %w", err)
	}

	planID, interval := p.getLocalPlan(checkout.Subscription.productID())
	if planID == "" {
		return fmt.Errorf("creem subscription %s has an unknown product", checkout.Subscription.ID)
	}

	sub.Provider = model.ProviderCreem
	sub.ProviderCustomerID = &checkout.Customer.ID
	sub.ProviderSubscriptionID = &checkout.Subscription.ID
	sub.ClearCheckout()
	sub.PlanID = planID
	sub.Interval = &interval
	sub.Status = p.mapCreemStatus(checkout.Subscription.Status)
	sub.CurrentPeriodEnd = checkout.Subscription.CurrentPeriodEnd
	sub.Amount = &checkout.Order.Amount
	sub.Currency = strings.ToLower(checkout.Order.Currency)

	if err := p.subscriptionService.UpdateSubscription(sub, providerEventID...); err != nil {
		return fmt.Errorf("failed to update subscription: %w", err)
	}

	slog.Info("creem checkout completed", "workspace_id", workspaceID, "plan_id", planID, "creem_sub_id", checkout.Subscription.ID)
	return nil
}

func (p *CreemProvider) handleSubscriptionUpdated(data json.RawMessage, providerEventID ...string) error {
	var subscription creemSubscription
	if err := json.Unmarshal(data, &subscription); err != nil {
		return fmt.Errorf("failed to parse subscription: %w", err)
	}

	sub, err := p.subscriptionService.ByProviderSubscriptionID(subscription.ID)
	if errors.Is(err, repository.ErrSubscriptionNotFound) {
		slog.Warn("creem subscription not found, skipping update", "creem_sub_id", subscription.ID)
		return nil
	}
	if err != nil {
		return err
	}

	if planID, interval := p.getLocalPlan(subscription.productID()); planID != "" {
		sub.PlanID = planID
		sub.Interval = &interval
	}

	sub.Status = p.mapCreemStatus(subscription.Status)
	if subscription.CurrentPeriodEnd != nil {
		sub.CurrentPeriodEnd = subscription.CurrentPeriodEnd
	}
	if subscription.LastTransaction != nil {
		sub.Amount = &subscription.LastTransaction.Amount
		sub.Currency = strings.ToLower(subscription.LastTransaction.Currency)
	}

	if err := p.subscriptionService.UpdateSubscription(sub, providerEventID...); err != nil {
		return fmt.Errorf("failed to update subscription: %w", err)
	}

	slog.Info("creem subscription updated", "workspace_id", sub.WorkspaceID, "creem_sub_id", subscription.ID, "status", sub.Status)
	return nil
}

func (p *CreemProvider) handleSubscriptionCanceled(data json.RawMessage, providerEventID ...string) error {
	var subscription struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &subscription); err != nil {
		return fmt.Errorf("failed to parse subscription: %w", err)
	}

	sub, err := p.subscriptionService.ByProviderSubscriptionID(subscription.ID)
	if errors.Is(err, repository.ErrSubscriptionNotFound) {
		slog.Warn("creem subscription not found, ignoring cancellation", "creem_sub_id", subscription.ID)
		return nil
	}
	if err != nil {
		return err
	}

	if err := p.subscriptionService.EndPaidAccess(sub, providerEventID...); err != nil {
		return fmt.Errorf("failed to downgrade subscription: %w", err)
	}

	slog.Info("creem paid access ended", "workspace_id", sub.WorkspaceID, "creem_sub_id", subscription.ID)
	return nil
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
		// Paid until current_period_end_date, then Creem sends subscription.canceled.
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
