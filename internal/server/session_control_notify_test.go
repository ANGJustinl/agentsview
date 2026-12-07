package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/fleet"
)

type controlPushTransport func(*http.Request) (*http.Response, error)

func (f controlPushTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestControlPushReceiptAndDeduplication(t *testing.T) {
	s := testServer(t, 10*time.Second)
	s.cfg.PublicURL = "https://desk.example.test"
	ctx := t.Context()
	require.NoError(t, s.controlStore().Use(ctx, true, func(st *fleet.ControlState) error {
		st.PutAttention(fleet.ControlAttention{ID: "run-fixture", Target: fleet.ControlTarget{
			Session: "session-fixture", Device: "device-fixture", Provider: "codex", Project: "project-fixture",
		}, Kind: "failure", Detail: "private tool contents", Created: time.Now(), Push: "pending"})
		return nil
	}))
	sends, lookups := 0, 0
	client := &http.Client{Transport: controlPushTransport(func(r *http.Request) (*http.Response, error) {
		var result string
		switch r.Method {
		case http.MethodPost:
			sends++
			var body map[string]string
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			require.Equal(t, "/send", r.URL.Path)
			require.Contains(t, body["content"], "attention=run-fixture&session=session-fixture")
			require.NotContains(t, body["content"], "private tool contents")
			result = `{"code":200,"data":"receipt-fixture"}`
		case http.MethodGet:
			lookups++
			require.Equal(t, "receipt-fixture", r.URL.Query().Get("shortCode"))
			require.Equal(t, "access-fixture", r.Header.Get("access-key"))
			result = `{"code":200,"data":{"status":2}}`
		default:
			t.Fatalf("Unexpected method %s", r.Method)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(result))}, nil
	})}
	for range 3 {
		require.NoError(t, s.flushControlNotifications(ctx, client, "token-fixture", "access-fixture"))
	}
	require.Equal(t, 1, sends)
	require.Equal(t, 1, lookups)
	page, err := s.controlAttention(ctx, "http", "run-fixture", "", nil)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, "delivered", page.Items[0].Push)
}
