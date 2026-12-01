package payment

import (
	"encoding/json"
	"errors"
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

func (s *StripeProvider) CreateCheckoutURL(workspaceID, workspaceSlug, planID, interval, customerEmail, customerName string) (string, error) {
	sub, err := s.subscriptionService.Subscription(workspaceID)
	if err != nil {
		return "", fmt.Errorf("failed to get subscription: %w", err)
	}

	priceID := s.getStripePriceID(planID, interval)
	if priceID == "" {
		return "", fmt.Errorf("no price configured for plan: %s (%s)", planID, interval)
	}
	checkoutExpiresAt := time.Now().Add(23 * time.Hour)
	checkoutURL, attemptID, reused, err := s.subscriptionService.BeginCheckout(workspaceID, s.Name(), planID, interval, checkoutExpiresAt, checkoutExpiresAt.Add(checkoutWebhookGrace))
	if err != nil {
		return "", err
	}
	if reused {
		return checkoutURL, nil
	}

	successURL := fmt.Sprintf("%s/app/%s/billing?session_id={CHECKOUT_SESSION_ID}", s.cfg.AppURL, workspaceSlug)
	cancelURL := fmt.Sprintf("%s/app/%s/billing", s.cfg.AppURL, workspaceSlug)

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
			"workspace_id":        workspaceID,
			"subscription_id":     sub.ID,
			"plan_id":             planID,
			"checkout_attempt_id": attemptID,
		},
		SubscriptionData: &stripe.CheckoutSessionSubscriptionDataParams{Metadata: map[string]string{
			"workspace_id":        workspaceID,
			"subscription_id":     sub.ID,
			"plan_id":             planID,
			"checkout_attempt_id": attemptID,
		}},
		AllowPromotionCodes: stripe.Bool(true),
		ExpiresAt:           stripe.Int64(checkoutExpiresAt.Unix()),
		ManagedPayments: &stripe.CheckoutSessionManagedPaymentsParams{
			Enabled: stripe.Bool(true),
		},
	}

	sess, err := checkoutsession.New(params)
	if err != nil {
		var stripeError *stripe.Error
		if errors.As(err, &stripeError) && stripeError.HTTPStatusCode >= 400 && stripeError.HTTPStatusCode < 500 {
			s.subscriptionService.RejectCheckout(workspaceID, attemptID)
		}
		return "", fmt.Errorf("failed to create checkout session: %w", err)
	}
	if sess == nil || sess.URL == "" {
		return "", fmt.Errorf("checkout response has no URL")
	}
	if err := s.subscriptionService.FinishCheckout(workspaceID, attemptID, sess.URL, checkoutExpiresAt, checkoutExpiresAt.Add(checkoutWebhookGrace)); err != nil {
		return "", err
	}

	slog.Info("stripe checkout created", "workspace_id", workspaceID, "plan_id", planID, "session_id", sess.ID)
	return sess.URL, nil
}

func (s *StripeProvider) BillingManagementURL(workspaceID, workspaceSlug string) (string, error) {
	sub, err := s.subscriptionService.Subscription(workspaceID)
	if err != nil {
		return "", fmt.Errorf("failed to get subscription: %w", err)
	}

	if sub.ProviderCustomerID == nil || *sub.ProviderCustomerID == "" {
		return "", fmt.Errorf("no customer portal available for free subscriptions")
	}

	returnURL := fmt.Sprintf("%s/app/%s/billing", s.cfg.AppURL, workspaceSlug)

	params := &stripe.BillingPortalSessionParams{
		Customer:  stripe.String(*sub.ProviderCustomerID),
		ReturnURL: stripe.String(returnURL),
	}

	portalSession, err := portalsession.New(params)
	if err != nil {
		return "", fmt.Errorf("failed to create customer portal session: %w", err)
	}

	slog.Info("stripe customer portal session created", "workspace_id", workspaceID)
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
		return s.syncSubscription(object.Subscription, object.Metadata["workspace_id"], event.ID)
	case "customer.subscription.created", "customer.subscription.updated", "customer.subscription.deleted":
		return s.syncSubscription(object.ID, "", event.ID)
	default:
		return nil
	}
}

func (s *StripeProvider) syncSubscription(subscriptionID, workspaceID, eventID string) error {
	subscription, err := stripesubscription.Get(subscriptionID, nil)
	if err != nil {
		return fmt.Errorf("failed to get stripe subscription: %w", err)
	}
	remote := s.providerSubscription(subscription)
	if remote.AccountID == "" {
		remote.AccountID = workspaceID
	}
	return s.subscriptionService.SyncProviderSubscription(s.Name(), remote, eventID)
}

func (s *StripeProvider) providerSubscription(subscription *stripe.Subscription) service.ProviderSubscription {
	remote := service.ProviderSubscription{
		ID:        subscription.ID,
		AccountID: subscription.Metadata["workspace_id"],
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
