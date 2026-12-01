package payment

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/stripe/stripe-go/v85"
	portalsession "github.com/stripe/stripe-go/v85/billingportal/session"
	checkoutsession "github.com/stripe/stripe-go/v85/checkout/session"
	stripesubscription "github.com/stripe/stripe-go/v85/subscription"
	"github.com/stripe/stripe-go/v85/webhook"
	"{{.ModulePath}}/internal/config"
	"{{.ModulePath}}/internal/model"
	"{{.ModulePath}}/internal/service"
)

type StripeProvider struct {
	cfg                 *config.Config
	subscriptionService *service.SubscriptionService
}

func NewStripeProvider(cfg *config.Config, subscriptionService *service.SubscriptionService) *StripeProvider {
	// Set Stripe API key
	stripe.Key = cfg.StripeSecretKey

	slog.Info("stripe provider initialized", "app_env", cfg.AppEnv)

	return &StripeProvider{
		cfg:                 cfg,
		subscriptionService: subscriptionService,
	}
}

func (s *StripeProvider) Name() string {
	return model.ProviderStripe
}

func (s *StripeProvider) CreateCheckoutURL(userID, planID, interval, customerEmail, customerName string) (string, error) {
	sub, err := s.subscriptionService.Subscription(userID)
	if err != nil {
		return "", fmt.Errorf("failed to get subscription: %w", err)
	}

	priceID := s.getStripePriceID(planID, interval)
	if priceID == "" {
		return "", fmt.Errorf("no price configured for plan: %s (%s)", planID, interval)
	}

	successURL := fmt.Sprintf("%s/app/billing?session_id={CHECKOUT_SESSION_ID}", s.cfg.AppURL)
	cancelURL := fmt.Sprintf("%s/app/billing", s.cfg.AppURL)

	params := &stripe.CheckoutSessionParams{
		Mode:       stripe.String(string(stripe.CheckoutSessionModeSubscription)),
		SuccessURL: stripe.String(successURL),
		CancelURL:  stripe.String(cancelURL),
		LineItems: []*stripe.CheckoutSessionLineItemParams{
			{
				Price:    stripe.String(priceID),
				Quantity: stripe.Int64(1),
			},
		},
		CustomerEmail: stripe.String(customerEmail),
		Metadata: map[string]string{
			"user_id":         userID,
			"subscription_id": sub.ID,
			"plan_id":         planID,
		},
		AllowPromotionCodes: stripe.Bool(true),
		ManagedPayments: &stripe.CheckoutSessionManagedPaymentsParams{
			Enabled: stripe.Bool(true),
		},
	}

	sess, err := checkoutsession.New(params)
	if err != nil {
		return "", fmt.Errorf("failed to create checkout session: %w", err)
	}

	slog.Info("stripe checkout created", "user_id", userID, "plan_id", planID, "session_id", sess.ID)
	return sess.URL, nil
}

func (s *StripeProvider) CustomerPortalURL(userID string) (string, error) {
	sub, err := s.subscriptionService.Subscription(userID)
	if err != nil {
		return "", fmt.Errorf("failed to get subscription: %w", err)
	}

	if sub.ProviderCustomerID == nil || *sub.ProviderCustomerID == "" {
		return "", fmt.Errorf("no customer portal available for free subscriptions")
	}

	returnURL := fmt.Sprintf("%s/app/billing", s.cfg.AppURL)

	params := &stripe.BillingPortalSessionParams{
		Customer:  stripe.String(*sub.ProviderCustomerID),
		ReturnURL: stripe.String(returnURL),
	}

	portalSession, err := portalsession.New(params)
	if err != nil {
		return "", fmt.Errorf("failed to create customer portal session: %w", err)
	}

	slog.Info("stripe customer portal session created", "user_id", userID)
	return portalSession.URL, nil
}

func (s *StripeProvider) HandleWebhook(payload []byte, headers http.Header) error {
	signature := headers.Get("Stripe-Signature")

	// Use ConstructEventWithOptions to ignore API version mismatch
	// Stripe's API versions are backwards compatible, so this is safe
	event, err := webhook.ConstructEventWithOptions(
		payload,
		signature,
		s.cfg.StripeWebhookSecret,
		webhook.ConstructEventOptions{
			IgnoreAPIVersionMismatch: true,
		},
	)
	if err != nil {
		return fmt.Errorf("failed to verify webhook signature: %w", err)
	}

	slog.Info("stripe webhook received", "event_type", event.Type)

	// The webhook only says which subscription changed. Its current state comes from Stripe.
	var object struct {
		ID           string            `json:"id"`
		Subscription string            `json:"subscription"`
		Metadata     map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal(event.Data.Raw, &object); err != nil {
		return fmt.Errorf("failed to parse webhook object: %w", err)
	}

	switch event.Type {
	case "checkout.session.completed":
		if object.Subscription == "" {
			return nil
		}
		return s.syncSubscription(object.Subscription, object.Metadata["user_id"])
	case "customer.subscription.created", "customer.subscription.updated", "customer.subscription.deleted":
		return s.syncSubscription(object.ID, "")
	default:
		return nil
	}
}

func (s *StripeProvider) syncSubscription(subscriptionID, userID string) error {
	subscription, err := stripesubscription.Get(subscriptionID, nil)
	if err != nil {
		return fmt.Errorf("failed to get stripe subscription: %w", err)
	}
	remote := s.providerSubscription(subscription)
	if remote.AccountID == "" {
		remote.AccountID = userID
	}
	return s.subscriptionService.SyncProviderSubscription(s.Name(), remote)
}

func (s *StripeProvider) providerSubscription(subscription *stripe.Subscription) service.ProviderSubscription {
	remote := service.ProviderSubscription{
		ID:        subscription.ID,
		AccountID: subscription.Metadata["user_id"],
		Status:    s.mapStripeStatus(subscription.Status),
		Ended:     subscription.Status == stripe.SubscriptionStatusCanceled || subscription.Status == stripe.SubscriptionStatusIncompleteExpired,
	}
	if subscription.Customer != nil {
		remote.CustomerID = subscription.Customer.ID
	}
	if subscription.CancelAtPeriodEnd || subscription.CancelAt > 0 {
		remote.Status = model.SubscriptionStatusCancelled
	}
	if subscription.Items != nil && len(subscription.Items.Data) > 0 {
		item := subscription.Items.Data[0]
		periodEnd := time.Unix(item.CurrentPeriodEnd, 0)
		remote.CurrentPeriodEnd = &periodEnd
		if item.Price != nil {
			remote.PlanID, remote.Interval = s.getLocalPlan(item.Price.ID)
			remote.Amount = int(item.Price.UnitAmount)
			remote.Currency = string(item.Price.Currency)
		}
	}
	return remote
}

func (s *StripeProvider) mapStripeStatus(status stripe.SubscriptionStatus) string {
	switch status {
	case stripe.SubscriptionStatusActive:
		return model.SubscriptionStatusActive
	case stripe.SubscriptionStatusTrialing:
		return model.SubscriptionStatusTrialing
	case stripe.SubscriptionStatusPastDue:
		return model.SubscriptionStatusPastDue
	case stripe.SubscriptionStatusIncomplete:
		return model.SubscriptionStatusIncomplete
	default:
		return model.SubscriptionStatusInactive
	}
}

func (s *StripeProvider) getStripePriceID(planID, interval string) string {
	switch {
	case planID == model.SubscriptionPlanPro && interval == model.SubscriptionIntervalMonthly:
		return s.cfg.StripePriceIDProMonthly
	case planID == model.SubscriptionPlanPro && interval == model.SubscriptionIntervalYearly:
		return s.cfg.StripePriceIDProYearly
	case planID == model.SubscriptionPlanEnterprise && interval == model.SubscriptionIntervalMonthly:
		return s.cfg.StripePriceIDEnterpriseMonthly
	case planID == model.SubscriptionPlanEnterprise && interval == model.SubscriptionIntervalYearly:
		return s.cfg.StripePriceIDEnterpriseYearly
	default:
		return ""
	}
}

// getLocalPlan maps a Stripe price to its plan and interval.
func (s *StripeProvider) getLocalPlan(priceID string) (planID, interval string) {
	switch priceID {
	case "":
		return "", ""
	case s.cfg.StripePriceIDProMonthly:
		return model.SubscriptionPlanPro, model.SubscriptionIntervalMonthly
	case s.cfg.StripePriceIDProYearly:
		return model.SubscriptionPlanPro, model.SubscriptionIntervalYearly
	case s.cfg.StripePriceIDEnterpriseMonthly:
		return model.SubscriptionPlanEnterprise, model.SubscriptionIntervalMonthly
	case s.cfg.StripePriceIDEnterpriseYearly:
		return model.SubscriptionPlanEnterprise, model.SubscriptionIntervalYearly
	default:
		return "", ""
	}
}
