package mailer

import (
	"context"
	"errors"
	"testing"

	"github.com/resend/resend-go/v2"
)

type resendSenderStub struct {
	request *resend.SendEmailRequest
	err     error
}

func (s *resendSenderStub) SendWithContext(_ context.Context, request *resend.SendEmailRequest) (*resend.SendEmailResponse, error) {
	s.request = request
	return &resend.SendEmailResponse{}, s.err
}

func TestResendMailerSendsMessage(t *testing.T) {
	client := &resendSenderStub{}
	provider := &ResendMailer{client: client, fromEmail: "from@example.com"}

	err := provider.Send(context.Background(), Message{
		To:      "to@example.com",
		Subject: "Welcome",
		Text:    "Hello from the test.",
		HTML:    "<p>Hello from the test.</p>",
	})
	if err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	if client.request == nil {
		t.Fatal("Send() did not call Resend")
	}
	if client.request.From != "from@example.com" || len(client.request.To) != 1 || client.request.To[0] != "to@example.com" {
		t.Fatalf("Resend request addresses = %#v", client.request)
	}
	if client.request.Subject != "Welcome" || client.request.Text != "Hello from the test." || client.request.Html != "<p>Hello from the test.</p>" {
		t.Fatalf("Resend request content = %#v", client.request)
	}
}

func TestResendMailerWrapsProviderError(t *testing.T) {
	client := &resendSenderStub{err: errors.New("provider unavailable")}
	provider := &ResendMailer{client: client, fromEmail: "from@example.com"}

	err := provider.Send(context.Background(), Message{To: "to@example.com"})
	if err == nil || !errors.Is(err, client.err) {
		t.Fatalf("Send() error = %v, want wrapped provider error", err)
	}
}

func TestNewResendMailerBaseURL(t *testing.T) {
	t.Run("empty keeps default", func(t *testing.T) {
		provider, err := NewResendMailer("re_test", "from@example.com", "")
		if err != nil {
			t.Fatalf("NewResendMailer() error = %v", err)
		}
		want := resend.NewClient("re_test").BaseURL.String()
		if got := provider.apiClient.BaseURL.String(); got != want {
			t.Fatalf("BaseURL = %q, want %q", got, want)
		}
	})

	t.Run("custom unosend URL", func(t *testing.T) {
		provider, err := NewResendMailer("un_test", "from@example.com", "https://api.unosend.co/")
		if err != nil {
			t.Fatalf("NewResendMailer() error = %v", err)
		}
		if got := provider.apiClient.BaseURL.String(); got != "https://api.unosend.co/" {
			t.Fatalf("BaseURL = %q, want %q", got, "https://api.unosend.co/")
		}
	})

	for _, baseURL := range []string{"not a url", "ftp://x"} {
		t.Run("invalid "+baseURL, func(t *testing.T) {
			if _, err := NewResendMailer("un_test", "from@example.com", baseURL); err == nil {
				t.Fatalf("NewResendMailer(%q) error = nil, want error", baseURL)
			}
		})
	}
}
