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

func NewDodoProvider(cfg *config.Config, subscriptions *service.SubscriptionService) *DodoProvider {
	baseURL := dodoAPI
	if cfg.DodoSandboxMode {
		baseURL = dodoTestAPI
	}
	return &DodoProvider{
		cfg:                 cfg,
		subscriptionService: subscriptions,
		client: &http.Client{
			Timeout: 10 * time.Second,
			// Keep the API key on Dodo Payments’ API host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		baseURL: baseURL,
	}
}

func (p *DodoProvider) Name() string {
	return model.ProviderDodo
}

func (p *DodoProvider) createCheckout(productID, returnURL, email, name string, metadata map[string]string) (string, int, error) {
	customer := map[string]string{"email": email}
	if name != "" {
		customer["name"] = name
	}

	body := map[string]any{
		"product_cart": []map[string]any{{"product_id": productID, "quantity": 1}},
		"return_url":   returnURL,
		"cancel_url":   returnURL,
		"customer":     customer,
		"metadata":     metadata,
		// Keep portal sessions separate when accounts share a payer email.
		"feature_flags": map[string]bool{"always_create_new_customer": true},
	}

	var checkout struct {
		URL string `json:"checkout_url"`
	}
	status, err := p.request(http.MethodPost, "/checkouts", body, &checkout)
	if err != nil {
		return "", status, fmt.Errorf("failed to create checkout: %w", err)
	}
	if checkout.URL == "" {
		return "", status, errors.New("checkout response has no URL")
	}
	return checkout.URL, status, nil
}

func (p *DodoProvider) customerPortalURL(accountID, returnURL string) (string, error) {
	sub, err := p.subscriptionService.Subscription(accountID)
	if err != nil {
		return "", fmt.Errorf("failed to get subscription: %w", err)
	}
	if sub.Provider != p.Name() || sub.ProviderCustomerID == nil || *sub.ProviderCustomerID == "" {
		return "", errors.New("no Dodo Payments customer for this subscription")
	}

	path := "/customers/" + url.PathEscape(*sub.ProviderCustomerID) + "/customer-portal/session?return_url=" + url.QueryEscape(returnURL)
	var portal struct {
		URL string `json:"link"`
	}
	if _, err := p.request(http.MethodPost, path, nil, &portal); err != nil {
		return "", fmt.Errorf("failed to create customer portal session: %w", err)
	}
	if portal.URL == "" {
		return "", errors.New("customer portal response has no URL")
	}
	return portal.URL, nil
}

// request returns the HTTP status so checkout can release a rejected attempt.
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
		return resp.StatusCode, fmt.Errorf("Dodo Payments returned HTTP %d", resp.StatusCode)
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
	// The webhook identifies the subscription. Fetch its current state from Dodo Payments.
	remote, err := p.fetchSubscription(event.Data.SubscriptionID)
	if err != nil {
		return err
	}
	return p.syncSubscription(remote, headers.Get("webhook-id"))
}

func (p *DodoProvider) fetchSubscription(subscriptionID string) (service.ProviderSubscription, error) {
	var subscription struct {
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
	if _, err := p.request(http.MethodGet, "/subscriptions/"+url.PathEscape(subscriptionID), nil, &subscription); err != nil {
		return service.ProviderSubscription{}, fmt.Errorf("failed to get Dodo Payments subscription: %w", err)
	}
	if subscription.ID != subscriptionID {
		return service.ProviderSubscription{}, errors.New("Dodo Payments returned an unexpected subscription ID")
	}

	status := model.SubscriptionStatusInactive
	switch subscription.Status {
	case "active":
		status = model.SubscriptionStatusActive
		// A scheduled cancellation keeps access through the current period.
		if subscription.CancelAtNextBillingDate {
			status = model.SubscriptionStatusCancelled
		}
	case "pending":
		status = model.SubscriptionStatusIncomplete
	case "past_due":
		status = model.SubscriptionStatusPastDue
	}

	planID, interval := p.getLocalPlan(subscription.ProductID)
	return service.ProviderSubscription{
		ID:               subscription.ID,
		CustomerID:       subscription.Customer.ID,
		AccountID:        subscription.Metadata[dodoAccountKey],
		Status:           status,
		PlanID:           planID,
		Interval:         interval,
		CurrentPeriodEnd: subscription.NextBillingDate,
		Amount:           subscription.Amount,
		Currency:         subscription.Currency,
		Ended:            subscription.Status == "cancelled" || subscription.Status == "expired" || subscription.Status == "failed",
	}, nil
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

// Each configured product identifies both a plan and a billing interval.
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
