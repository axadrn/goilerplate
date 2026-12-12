package mailer

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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
		if provider == nil {
			t.Fatal("NewResendMailer() returned nil")
		}
	})

	t.Run("custom base URL sends to that host", func(t *testing.T) {
		var called bool
		var gotAuth string
		var gotReq resend.SendEmailRequest
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/emails" {
				http.NotFound(w, r)
				return
			}
			called = true
			gotAuth = r.Header.Get("Authorization")
			if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
				t.Errorf("decode request: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"em_test"}`))
		}))
		defer server.Close()

		provider, err := NewResendMailer("un_test", "from@example.com", server.URL+"/")
		if err != nil {
			t.Fatalf("NewResendMailer() error = %v", err)
		}
		err = provider.Send(context.Background(), Message{
			To:      "to@example.com",
			Subject: "Welcome",
			Text:    "Hello from the test.",
		})
		if err != nil {
			t.Fatalf("Send() error = %v", err)
		}
		if !called {
			t.Fatal("Send() did not hit the custom base URL")
		}
		if gotAuth != "Bearer un_test" || gotReq.From != "from@example.com" || len(gotReq.To) != 1 || gotReq.To[0] != "to@example.com" {
			t.Fatalf("request = auth:%q body:%#v", gotAuth, gotReq)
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
