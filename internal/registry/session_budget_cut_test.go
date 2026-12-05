package registry

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crier-dev/crier/internal/webhook"
	"github.com/stretchr/testify/require"
)

func TestSessionDispatchRetainsBlockingEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		status         int
		cut, permanent bool
		slow           bool
	}{
		{"refusal", http.StatusBadRequest, false, true, false},
		{"503", http.StatusServiceUnavailable, false, false, false},
		{"upstream timeout", http.StatusGatewayTimeout, true, false, false},
		{"partial 200", http.StatusOK, true, false, true},
		{"slow handler", 0, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The fast refusal has 100x the old 100ms budget to tolerate host
			// scheduling delays. Slow cases terminate on their request deadline,
			// not on a competing handler sleep.
			budget := 200 * time.Millisecond
			if tc.name == "refusal" {
				budget = 10 * time.Second
			}
			t.Logf("dispatch budget=%s (refusal: 100x previous 100ms; slow: handler waits for cancellation)", budget)
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case entered <- struct{}{}:
				default:
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				if tc.status == http.StatusOK {
					_, _ = w.Write([]byte(`{"reply":"incomplete exchange"}`))
					w.(http.Flusher).Flush()
				}
				if tc.slow {
					select {
					case <-r.Context().Done():
					case <-release:
					}
				}
			}))
			t.Cleanup(receiver.Close)
			t.Cleanup(func() { close(release) })
			store := NewMemoryStore()
			require.NoError(t, store.Register(&Agent{ID: "receiver", Webhook: &webhook.Config{URL: receiver.URL}}))
			h := NewHandler(store)
			h.SetWebhookDriver(webhook.NewDriver(webhook.NewClient(15*time.Second, nil), webhook.NewMemoryQueue(), webhook.DefaultDriverConfig()))
			result, err := NewSessionDeliverer(h).DispatchDelivery(context.Background(), "receiver", DeliveryRequest{
				Entry: &InboxEntry{ID: "message.receiver", Payload: []byte(`{"text":"hello"}`)}, TimeoutMs: int(budget / time.Millisecond),
			})
			require.Error(t, err)
			var dispatch *DispatchError
			var blocking *webhook.BlockingDeliveryError
			require.ErrorAs(t, err, &dispatch)
			require.ErrorAs(t, err, &blocking, "do not flatten timeout vs refusal evidence")
			require.Equal(t, 1, blocking.Attempts)
			require.Equal(t, budget, blocking.Budget)
			select {
			case <-entered:
			default:
				t.Fatal("handler was never reached; deadline classification is not evidence of the controlled endpoint")
			}
			require.Equal(t, tc.cut, blocking.Cut)
			require.Equal(t, tc.permanent, errors.Is(err, webhook.ErrPermanent))
			require.Equal(t, !tc.permanent, blocking.BudgetExhausted)
			require.Empty(t, result.Reply, "partial answers cannot enter the successful receipt cache")
			if tc.slow {
				require.ErrorIs(t, err, context.DeadlineExceeded)
			}
		})
	}
}
