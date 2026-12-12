package payment

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"

	"{{.ModulePath}}/internal/config"
	"{{.ModulePath}}/internal/model"
	"{{.ModulePath}}/internal/service"
)

const (
	dodoAPI     = "https://live.dodopayments.com"
	dodoTestAPI = "https://test.dodopayments.com"
)

type DodoProvider struct {
	cfg                 *config.Config
	subscriptionService *service.SubscriptionService
	client              *http.Client
	baseURL             string
}

func NewDodoProvider(cfg *config.Config, subscriptionService *service.SubscriptionService) *DodoProvider {
	baseURL := dodoAPI
	if cfg.DodoSandboxMode {
		baseURL = dodoTestAPI
		slog.Info("dodo using test mode", "app_env", cfg.AppEnv)
	} else {
		slog.Info("dodo using live mode", "app_env", cfg.AppEnv)
	}

	return &DodoProvider{
		cfg:                 cfg,
		subscriptionService: subscriptionService,
		client: &http.Client{
			Timeout: 10 * time.Second,
			// Never follow a redirect, so the API key stays on Dodo Payments' API host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		baseURL: baseURL,
	}
}

func (p *DodoProvider) Name() string {
	return model.ProviderDodo
}

func (p *DodoProvider) CreateCheckoutURL(workspaceID, workspaceSlug, planID, interval, customerEmail, customerName string) (string, error) {
	productID := p.getDodoProductID(planID, interval)
	if productID == "" {
		return "", fmt.Errorf("no product configured for plan: %s (%s)", planID, interval)
	}
	// Dodo Payments checkout sessions expire after 24 hours.
	checkoutExpiresAt := time.Now().Add(24 * time.Hour)
	checkoutURL, attemptID, reused, err := p.subscriptionService.BeginCheckout(workspaceID, p.Name(), planID, interval, checkoutExpiresAt, checkoutExpiresAt.Add(checkoutWebhookGrace))
	if err != nil {
		return "", err
	}
	if reused {
		return checkoutURL, nil
	}

	customer := map[string]string{"email": customerEmail}
	if customerName != "" {
		customer["name"] = customerName
	}
	returnURL := fmt.Sprintf("%s/app/%s/billing", p.cfg.AppURL, workspaceSlug)
	body := map[string]any{
		"product_cart": []map[string]any{{"product_id": productID, "quantity": 1}},
		"return_url":   returnURL,
		"cancel_url":   returnURL,
		"customer":     customer,
		"metadata": map[string]string{
			"workspace_id":        workspaceID,
			"checkout_attempt_id": attemptID,
		},
		// Keep portal sessions separate when accounts share a payer email.
		"feature_flags": map[string]bool{"always_create_new_customer": true},
	}
	var checkout struct {
		SessionID   string `json:"session_id"`
		CheckoutURL string `json:"checkout_url"`
	}
	status, err := p.request(http.MethodPost, "/checkouts", body, &checkout)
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
	slog.Info("dodo checkout created", "workspace_id", workspaceID, "plan_id", planID, "session_id", checkout.SessionID)
	return checkout.CheckoutURL, nil
}

func (p *DodoProvider) BillingManagementURL(workspaceID, workspaceSlug string) (string, error) {
	sub, err := p.subscriptionService.Subscription(workspaceID)
	if err != nil {
		return "", fmt.Errorf("failed to get subscription: %w", err)
	}

	if sub.Provider != p.Name() || sub.ProviderCustomerID == nil || *sub.ProviderCustomerID == "" {
		return "", fmt.Errorf("no customer portal available for free subscriptions")
	}

	returnURL := fmt.Sprintf("%s/app/%s/billing", p.cfg.AppURL, workspaceSlug)
	path := "/customers/" + url.PathEscape(*sub.ProviderCustomerID) + "/customer-portal/session?return_url=" + url.QueryEscape(returnURL)
	var portal struct {
		URL string `json:"link"`
	}
	if _, err := p.request(http.MethodPost, path, nil, &portal); err != nil {
		return "", fmt.Errorf("failed to create customer portal session: %w", err)
	}
	if portal.URL == "" {
		return "", fmt.Errorf("customer portal response has no URL")
	}

	slog.Info("dodo customer portal link created", "workspace_id", workspaceID)
	return portal.URL, nil
}

// request sends a request to the Dodo Payments API and decodes the JSON response.
// It returns the HTTP status so callers can tell a rejected request from an outage.
func (p *DodoProvider) request(method, path string, body, result any) (int, error) {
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
	req.Header.Set("Authorization", "Bearer "+p.cfg.DodoAPIKey)

	resp, err := p.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("dodo returned HTTP %d", resp.StatusCode)
	}
	return resp.StatusCode, json.NewDecoder(resp.Body).Decode(result)
}

func (p *DodoProvider) HandleWebhook(payload []byte, headers http.Header) error {
	if p.cfg.DodoWebhookSecret == "" {
		return errors.New("invalid webhook signature: no webhook secret configured")
	}
	verifier, err := standardwebhooks.NewWebhook(p.cfg.DodoWebhookSecret)
	if err != nil {
		return fmt.Errorf("failed to create webhook verifier: %w", err)
	}
	if err := verifier.Verify(payload, headers); err != nil {
		return fmt.Errorf("invalid webhook signature: %w", err)
	}

	var event struct {
		Type string `json:"type"`
		Data struct {
			SubscriptionID string `json:"subscription_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(payload, &event); err != nil {
		return fmt.Errorf("failed to parse webhook: %w", err)
	}
	if !strings.HasPrefix(event.Type, "subscription.") {
		return nil
	}
	if event.Data.SubscriptionID == "" {
		return errors.New("webhook has no subscription ID")
	}

	slog.Info("dodo webhook received", "event_type", event.Type)

	// The webhook only says which subscription changed. Its current state comes from Dodo Payments.
	return p.syncSubscription(event.Data.SubscriptionID, headers.Get("webhook-id"))
}

func (p *DodoProvider) syncSubscription(subscriptionID, eventID string) error {
	var subscription dodoSubscription
	if _, err := p.request(http.MethodGet, "/subscriptions/"+url.PathEscape(subscriptionID), nil, &subscription); err != nil {
		return fmt.Errorf("failed to get dodo subscription: %w", err)
	}
	if subscription.ID != subscriptionID {
		return errors.New("dodo returned an unexpected subscription ID")
	}
	remote := p.providerSubscription(subscription)
	return p.subscriptionService.SyncProviderSubscription(p.Name(), remote, eventID)
}

type dodoSubscription struct {
	ID                      string            `json:"subscription_id"`
	ProductID               string            `json:"product_id"`
	Status                  string            `json:"status"`
	NextBillingDate         *time.Time        `json:"next_billing_date"`
	CancelAtNextBillingDate bool              `json:"cancel_at_next_billing_date"`
	Amount                  int               `json:"recurring_pre_tax_amount"`
	Currency                string            `json:"currency"`
	Metadata                map[string]string `json:"metadata"`
	Customer                struct {
		ID string `json:"customer_id"`
	} `json:"customer"`
}

func (p *DodoProvider) providerSubscription(subscription dodoSubscription) service.ProviderSubscription {
	remote := service.ProviderSubscription{
		ID:               subscription.ID,
		CustomerID:       subscription.Customer.ID,
		AccountID:        subscription.Metadata["workspace_id"],
		Status:           p.mapDodoStatus(subscription.Status, subscription.CancelAtNextBillingDate),
		CurrentPeriodEnd: subscription.NextBillingDate,
		Amount:           subscription.Amount,
		Currency:         subscription.Currency,
		Ended:            subscription.Status == "cancelled" || subscription.Status == "expired" || subscription.Status == "failed",
	}
	remote.PlanID, remote.Interval = p.getLocalPlan(subscription.ProductID)
	return remote
}

func (p *DodoProvider) mapDodoStatus(status string, cancelAtNextBillingDate bool) string {
	switch status {
	case "active":
		// A scheduled cancellation keeps access through the current period.
		if cancelAtNextBillingDate {
			return model.SubscriptionStatusCancelled
		}
		return model.SubscriptionStatusActive
	case "pending":
		return model.SubscriptionStatusIncomplete
	case "past_due", "on_hold":
		// Dodo stops access on on_hold. goilerplate applies its own PastDueGraceDays first.
		return model.SubscriptionStatusPastDue
	default:
		return model.SubscriptionStatusInactive
	}
}

func (p *DodoProvider) getDodoProductID(planID, interval string) string {
	switch {
	case planID == model.SubscriptionPlanPro && interval == model.SubscriptionIntervalMonthly:
		return p.cfg.DodoProductIDProMonthly
	case planID == model.SubscriptionPlanPro && interval == model.SubscriptionIntervalYearly:
		return p.cfg.DodoProductIDProYearly
	case planID == model.SubscriptionPlanEnterprise && interval == model.SubscriptionIntervalMonthly:
		return p.cfg.DodoProductIDEnterpriseMonthly
	case planID == model.SubscriptionPlanEnterprise && interval == model.SubscriptionIntervalYearly:
		return p.cfg.DodoProductIDEnterpriseYearly
	default:
		return ""
	}
}

// getLocalPlan maps a Dodo Payments product to its plan and interval. Each plan and interval is its own Dodo Payments product.
func (p *DodoProvider) getLocalPlan(productID string) (planID, interval string) {
	switch productID {
	case "":
		return "", ""
	case p.cfg.DodoProductIDProMonthly:
		return model.SubscriptionPlanPro, model.SubscriptionIntervalMonthly
	case p.cfg.DodoProductIDProYearly:
		return model.SubscriptionPlanPro, model.SubscriptionIntervalYearly
	case p.cfg.DodoProductIDEnterpriseMonthly:
		return model.SubscriptionPlanEnterprise, model.SubscriptionIntervalMonthly
	case p.cfg.DodoProductIDEnterpriseYearly:
		return model.SubscriptionPlanEnterprise, model.SubscriptionIntervalYearly
	default:
		return "", ""
	}
}
