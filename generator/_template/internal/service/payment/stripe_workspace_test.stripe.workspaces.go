package payment

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"
	"{{.ModulePath}}/internal/config"
	"{{.ModulePath}}/internal/model"
)

func TestStripeMapsProviderStatuses(t *testing.T) {
	provider := &StripeProvider{}
	tests := map[stripe.SubscriptionStatus]string{
		"active": model.SubscriptionStatusActive, "trialing": model.SubscriptionStatusTrialing,
		"past_due": model.SubscriptionStatusPastDue, "incomplete": model.SubscriptionStatusIncomplete,
		"unpaid": model.SubscriptionStatusInactive, "paused": model.SubscriptionStatusInactive,
	}
	for input, want := range tests {
		if got := provider.mapStripeStatus(input); got != want {
			t.Fatalf("mapStripeStatus(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestStripeRejectsInvalidWebhookSignature(t *testing.T) {
	provider := &StripeProvider{cfg: &config.Config{StripeWebhookSecret: "webhook-secret"}}
	err := provider.HandleWebhook([]byte(`{"id":"event"}`), http.Header{"Stripe-Signature": {"invalid"}})
	if err == nil || !strings.Contains(err.Error(), "verify webhook signature") {
		t.Fatalf("HandleWebhook() error = %v, want signature verification error", err)
	}
}

func TestStripeSubscriptionMapsToLocalState(t *testing.T) {
	provider := &StripeProvider{cfg: &config.Config{StripePriceIDEnterpriseYearly: "price_enterprise_yearly"}}
	periodEnd := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	remote := provider.providerSubscription(&stripe.Subscription{
		ID: "sub_1", Status: stripe.SubscriptionStatusActive, CancelAtPeriodEnd: true,
		Customer: &stripe.Customer{ID: "cus_1"},
		Metadata: map[string]string{"workspace_id": "account-1"},
		Items: &stripe.SubscriptionItemList{Data: []*stripe.SubscriptionItem{{
			CurrentPeriodEnd: periodEnd.Unix(),
			Price:            &stripe.Price{ID: "price_enterprise_yearly", UnitAmount: 9900, Currency: "usd"},
		}}},
	})
	if remote.ID != "sub_1" || remote.CustomerID != "cus_1" || remote.AccountID != "account-1" ||
		remote.PlanID != model.SubscriptionPlanEnterprise || remote.Interval != model.SubscriptionIntervalYearly ||
		remote.Status != model.SubscriptionStatusCancelled || remote.Amount != 9900 || remote.Currency != "usd" ||
		remote.CurrentPeriodEnd == nil || !remote.CurrentPeriodEnd.Equal(periodEnd) || remote.Ended {
		t.Fatalf("providerSubscription() = %#v", remote)
	}
}

func TestStripeCanceledSubscriptionEndsAccess(t *testing.T) {
	provider := &StripeProvider{cfg: &config.Config{}}
	remote := provider.providerSubscription(&stripe.Subscription{ID: "sub_1", Status: stripe.SubscriptionStatusCanceled})
	if !remote.Ended {
		t.Fatalf("canceled subscription = %#v, want ended", remote)
	}
}
