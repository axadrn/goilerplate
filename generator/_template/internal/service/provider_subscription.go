package service

import (
	"strings"
	"time"

	"{{.ModulePath}}/internal/model"
)

// ProviderSubscription is the current state of one subscription at the payment provider.
// Payment adapters fetch it from the provider's API on every webhook, so the order,
// delay and repetition of webhooks never matter: the latest state always wins.
type ProviderSubscription struct {
	ID         string
	CustomerID string
	// AccountID is the workspace or user ID the checkout was started for.
	AccountID        string
	PlanID           string
	Interval         string
	Status           string
	CurrentPeriodEnd *time.Time
	Amount           int
	Currency         string
	// Ended means the subscription is over and paid access stops now.
	Ended bool
}

func applyProviderSubscription(sub *model.Subscription, provider string, remote ProviderSubscription) {
	sub.Provider = provider
	sub.ProviderCustomerID = &remote.CustomerID
	sub.ProviderSubscriptionID = &remote.ID
	if remote.PlanID != "" {
		sub.PlanID = remote.PlanID
		sub.Interval = &remote.Interval
	}
	sub.Status = remote.Status
	sub.CurrentPeriodEnd = remote.CurrentPeriodEnd
	sub.Amount = &remote.Amount
	sub.Currency = strings.ToLower(remote.Currency)
}
