package payment

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"

	"{{.ModulePath}}/internal/config"
	"{{.ModulePath}}/internal/model"
	"{{.ModulePath}}/internal/repository"
	"{{.ModulePath}}/internal/service"
	"{{.ModulePath}}/internal/testutil"
)

// fakeDodo plays the Dodo Payments API. Subscription is what GET /subscriptions/{id} returns.
type fakeDodo struct {
	Subscription map[string]any
	Checkouts    int
}

func newDodoTest(t *testing.T) (*DodoProvider, *service.SubscriptionService, testutil.UserFixture, *fakeDodo) {
	t.Helper()
	database := testutil.NewDatabase(t)
	fixture := testutil.SeedUser(t, database, testutil.UserOptions{ID: "dodo-workspace_id"})
	subscriptions := service.NewSubscriptionService(repository.NewSubscriptionRepository(database), repository.NewAdminRepository(database))
	provider := NewDodoProvider(&config.Config{
		AppURL:                        "https://app.example.com",
		DodoAPIKey:                    "dodo_test_key",
		DodoWebhookSecret:             base64.StdEncoding.EncodeToString([]byte("local-webhook-signing-fixture")),
		DodoSandboxMode:               true,
		DodoProductIDProMonthly:       "pdt_pro_monthly",
		DodoProductIDEnterpriseYearly: "pdt_enterprise_yearly",
	}, subscriptions)

	billingURL := "https://app.example.com/app/" + fixture.Workspace.Slug + "/billing"
	api := &fakeDodo{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer dodo_test_key" {
			t.Errorf("%s %s without API key", r.Method, r.URL.Path)
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /checkouts":
			api.Checkouts++
			var body struct {
				Metadata  map[string]string `json:"metadata"`
				ReturnURL string            `json:"return_url"`
				Cart      []struct {
					ProductID string `json:"product_id"`
					Quantity  int    `json:"quantity"`
				} `json:"product_cart"`
				Flags map[string]bool `json:"feature_flags"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode checkout: %v", err)
			}
			if body.Metadata["workspace_id"] != fixture.Workspace.ID || body.ReturnURL != billingURL ||
				len(body.Cart) != 1 || body.Cart[0].ProductID != "pdt_pro_monthly" || body.Cart[0].Quantity != 1 ||
				!body.Flags["always_create_new_customer"] {
				t.Errorf("checkout = %#v", body)
			}
			json.NewEncoder(w).Encode(map[string]string{"session_id": "cks_1", "checkout_url": "https://test.checkout.dodopayments.com/session/cks_1"})
		case "GET /subscriptions/sub_1":
			json.NewEncoder(w).Encode(api.Subscription)
		case "POST /customers/cus_1/customer-portal/session":
			if r.URL.Query().Get("return_url") != billingURL {
				t.Errorf("wrong portal return URL: %s", r.URL)
			}
			json.NewEncoder(w).Encode(map[string]string{"link": "https://customer.dodopayments.com/session/1"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	provider.baseURL = server.URL
	return provider, subscriptions, fixture, api
}

func dodoSubscriptionState(status, productID, accountID string) map[string]any {
	return map[string]any{
		"subscription_id":          "sub_1",
		"status":                   status,
		"product_id":               productID,
		"customer":                 map[string]string{"customer_id": "cus_1"},
		"next_billing_date":        "2030-01-01T00:00:00Z",
		"recurring_pre_tax_amount": 1200,
		"currency":                 "USD",
		"metadata":                 map[string]string{"workspace_id": accountID},
	}
}

func sendDodoWebhook(t *testing.T, provider *DodoProvider, eventID, eventType, subscriptionID string) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{
		"type": eventType,
		"data": map[string]string{"subscription_id": subscriptionID},
	})
	verifier, err := standardwebhooks.NewWebhook(provider.cfg.DodoWebhookSecret)
	if err != nil {
		t.Fatalf("NewWebhook() error = %v", err)
	}
	now := time.Now()
	signature, err := verifier.Sign(eventID, now, payload)
	if err != nil {
		t.Fatalf("Sign() error = %v", err)
	}
	headers := make(http.Header)
	headers.Set("webhook-id", eventID)
	headers.Set("webhook-timestamp", fmt.Sprint(now.Unix()))
	headers.Set("webhook-signature", signature)
	if err := provider.HandleWebhook(payload, headers); err != nil {
		t.Fatalf("HandleWebhook(%s) error = %v", eventType, err)
	}
}

func completeDodoCheckout(t *testing.T, provider *DodoProvider) {
	t.Helper()
	sendDodoWebhook(t, provider, "evt_active", "subscription.active", "sub_1")
}

func TestDodoMapsProviderStatuses(t *testing.T) {
	provider := &DodoProvider{}
	tests := []struct {
		status string
		cancel bool
		want   string
	}{
		{status: "active", want: model.SubscriptionStatusActive},
		{status: "active", cancel: true, want: model.SubscriptionStatusCancelled},
		{status: "pending", want: model.SubscriptionStatusIncomplete},
		{status: "past_due", want: model.SubscriptionStatusPastDue},
		{status: "on_hold", want: model.SubscriptionStatusPastDue},
		{status: "cancelled", want: model.SubscriptionStatusInactive},
		{status: "expired", want: model.SubscriptionStatusInactive},
		{status: "failed", want: model.SubscriptionStatusInactive},
	}
	for _, tc := range tests {
		if got := provider.mapDodoStatus(tc.status, tc.cancel); got != tc.want {
			t.Fatalf("mapDodoStatus(%q, %v) = %q, want %q", tc.status, tc.cancel, got, tc.want)
		}
	}
}

func TestDodoRejectsInvalidWebhookSignature(t *testing.T) {
	provider := &DodoProvider{cfg: &config.Config{DodoWebhookSecret: base64.StdEncoding.EncodeToString([]byte("local-webhook-signing-fixture"))}}
	err := provider.HandleWebhook([]byte(`{"type":"subscription.active","data":{"subscription_id":"sub_1"}}`), http.Header{"Webhook-Signature": {"invalid"}})
	if err == nil || !strings.Contains(err.Error(), "invalid webhook signature") {
		t.Fatalf("HandleWebhook() error = %v, want signature verification error", err)
	}
}

func TestDodoCheckoutLinksSubscriptionToAccount(t *testing.T) {
	provider, subscriptions, fixture, api := newDodoTest(t)
	api.Subscription = dodoSubscriptionState("active", "pdt_pro_monthly", fixture.Workspace.ID)

	completeDodoCheckout(t, provider)

	sub, err := subscriptions.Subscription(fixture.Workspace.ID)
	if err != nil {
		t.Fatalf("Subscription() error = %v", err)
	}
	if sub.Provider != model.ProviderDodo || sub.PlanID != model.SubscriptionPlanPro || stringValue(sub.Interval) != model.SubscriptionIntervalMonthly ||
		stringValue(sub.ProviderCustomerID) != "cus_1" || stringValue(sub.ProviderSubscriptionID) != "sub_1" ||
		sub.Amount == nil || *sub.Amount != 1200 || sub.Currency != "usd" || !sub.IsActive() {
		t.Fatalf("subscription = %#v", sub)
	}
}

func TestDodoPlanChangeUpdatesPlanAndInterval(t *testing.T) {
	provider, subscriptions, fixture, api := newDodoTest(t)
	api.Subscription = dodoSubscriptionState("active", "pdt_pro_monthly", fixture.Workspace.ID)
	completeDodoCheckout(t, provider)

	api.Subscription["product_id"] = "pdt_enterprise_yearly"
	sendDodoWebhook(t, provider, "evt_plan_changed", "subscription.plan_changed", "sub_1")

	sub, err := subscriptions.Subscription(fixture.Workspace.ID)
	if err != nil {
		t.Fatalf("Subscription() error = %v", err)
	}
	if sub.PlanID != model.SubscriptionPlanEnterprise || stringValue(sub.Interval) != model.SubscriptionIntervalYearly {
		t.Fatalf("updated subscription = %#v", sub)
	}
}

func TestDodoLateCheckoutEventCannotRestoreCanceledAccess(t *testing.T) {
	provider, subscriptions, fixture, api := newDodoTest(t)
	api.Subscription = dodoSubscriptionState("active", "pdt_pro_monthly", fixture.Workspace.ID)
	completeDodoCheckout(t, provider)

	api.Subscription["status"] = "cancelled"
	sendDodoWebhook(t, provider, "evt_cancelled", "subscription.cancelled", "sub_1")
	// Dodo retries the active event after the cancellation.
	sendDodoWebhook(t, provider, "evt_late_active", "subscription.active", "sub_1")

	sub, err := subscriptions.Subscription(fixture.Workspace.ID)
	if err != nil {
		t.Fatalf("Subscription() error = %v", err)
	}
	if sub.HasProviderSubscription() || sub.IsActive() {
		t.Fatalf("canceled subscription = %#v", sub)
	}
}

func TestDodoCheckoutIsReusedForTheWorkspace(t *testing.T) {
	provider, _, fixture, api := newDodoTest(t)

	for range 2 {
		url, err := provider.CreateCheckoutURL(fixture.Workspace.ID, fixture.Workspace.Slug, model.SubscriptionPlanPro, model.SubscriptionIntervalMonthly, fixture.User.Email, fixture.User.Name)
		if err != nil || url != "https://test.checkout.dodopayments.com/session/cks_1" {
			t.Fatalf("CreateCheckoutURL() = %q, %v", url, err)
		}
	}
	if api.Checkouts != 1 {
		t.Fatalf("Dodo received %d checkout requests, want 1", api.Checkouts)
	}
}

func TestDodoBillingManagementOpensCustomerPortal(t *testing.T) {
	provider, _, fixture, api := newDodoTest(t)
	api.Subscription = dodoSubscriptionState("active", "pdt_pro_monthly", fixture.Workspace.ID)
	completeDodoCheckout(t, provider)

	url, err := provider.BillingManagementURL(fixture.Workspace.ID, fixture.Workspace.Slug)
	if err != nil || url != "https://customer.dodopayments.com/session/1" {
		t.Fatalf("BillingManagementURL() = %q, %v", url, err)
	}
}
