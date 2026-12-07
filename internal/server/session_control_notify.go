package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/fleet"
)

func (s *Server) signalControlNotifications() {
	if s.wristPublisher != nil {
		s.wristPublisher.wake()
	}
	select {
	case s.controlRuntime.notify <- struct{}{}:
	default:
	}
}

// Start a single sender. A persisted "sending" record is deliberately never
// resubmitted after restart because the external API has no idempotency key.
func (s *Server) startControlNotifications(ctx context.Context) func() {
	token := os.Getenv("AGENTSVIEW_CONTROL_PUSHPLUS_TOKEN")
	if s.controlRuntime.notify == nil || token == "" {
		return func() {}
	}
	access := os.Getenv("AGENTSVIEW_CONTROL_PUSHPLUS_ACCESS_KEY")
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := s.controlStore().Use(ctx, true, func(st *fleet.ControlState) error {
			for _, item := range st.Attention {
				if item.Push == "sending" {
					item.Push = "unknown"
					st.PutAttention(item)
				}
			}
			return nil
		}); err != nil {
			log.Printf("session control notification startup: %v", err)
			return
		}
		s.signalControlNotifications()
		tick := time.NewTicker(30 * time.Second)
		defer tick.Stop()
		client := &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			case <-s.controlRuntime.notify:
			}
			if err := s.flushControlNotifications(ctx, client, token, access); err != nil && ctx.Err() == nil {
				log.Printf("session control notification update: %v", err)
			}
		}
	}()
	return func() { cancel(); <-done }
}

func (s *Server) flushControlNotifications(ctx context.Context, client *http.Client, token, access string) error {
	if !s.ConfigSnapshot().PageEnabled("desk") {
		return nil
	}
	origin, err := url.Parse(s.frictionPublicURL())
	if err != nil || origin.Scheme != "https" || origin.Host == "" {
		return nil
	}
	var pending []fleet.ControlAttention
	err = s.controlStore().Use(ctx, false, func(st *fleet.ControlState) error {
		for _, item := range st.Attention {
			if s.controlProviderEnabled(item.Target.Provider) && (item.Push == "pending" ||
				(access != "" && item.Push == "accepted" && item.Receipt != "")) {
				pending = append(pending, item)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	slices.SortFunc(pending, func(a, b fleet.ControlAttention) int {
		if a.Push != b.Push {
			if a.Push == "pending" {
				return -1
			}
			return 1
		}
		return a.Created.Compare(b.Created)
	})
	pending = pending[:min(len(pending), 20)]
	for _, item := range pending {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if item.Push == "accepted" {
			state := controlPushResult(ctx, client, access, item.Receipt)
			if state == "" && time.Since(item.Created) > time.Hour {
				state = "unknown"
			}
			if state != "" {
				if err := s.setControlPush(ctx, item.ID, "accepted", state, item.Receipt); err != nil {
					return err
				}
			}
			continue
		}
		if item.Kind != "failure" {
			expiration := item.Expires
			closed := item.Acknowledged
			if item.Approval != "" {
				if err := s.controlStore().Use(ctx, false, func(st *fleet.ControlState) error {
					a := st.Approvals[item.Approval]
					closed = a.State != "pending"
					expiration = &a.Expires
					return nil
				}); err != nil {
					return err
				}
			}
			if closed || expiration == nil || !time.Now().Before(*expiration) {
				if err := s.setControlPush(ctx, item.ID, "pending", "skipped", ""); err != nil {
					return err
				}
				continue
			}
		}
		if err := s.setControlPush(ctx, item.ID, "pending", "sending", ""); err != nil {
			return err
		}
		target := s.attentionTarget(ctx, item)
		device := target.Device
		if state, err := s.fleetStore(ctx).Snapshot(); err == nil && state.Devices[device].Name != "" {
			device = state.Devices[device].Name
		}
		title := "AgentsView · Turn failed"
		if item.Kind != "failure" {
			title = "AgentsView · Approval requested"
		}
		link := origin.JoinPath("desk")
		params := url.Values{"attention": {item.ID}}
		if target.Session != "" {
			params.Set("session", target.Session)
		}
		link.RawQuery = params.Encode()
		body, _ := json.Marshal(map[string]string{"token": token, "title": title,
			"content": strings.Join([]string{device, target.Project, link.String()}, "\n"), "template": "txt"})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://www.pushplus.plus/send", bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		state, receipt := sendControlPush(client, req)
		if err := s.setControlPush(ctx, item.ID, "sending", state, receipt); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) setControlPush(ctx context.Context, id, from, to, receipt string) error {
	return s.controlStore().Use(ctx, true, func(st *fleet.ControlState) error {
		item, ok := st.Attention[id]
		if !ok || item.Push != from {
			return fleet.ErrControlConflict
		}
		item.Push, item.Receipt = to, receipt
		st.PutAttention(item)
		return nil
	})
}

func sendControlPush(client *http.Client, req *http.Request) (string, string) {
	res, err := client.Do(req)
	if err != nil {
		return "unknown", ""
	}
	defer res.Body.Close()
	var body struct {
		Code int
		Data string
	}
	if res.StatusCode >= 500 || json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&body) != nil {
		return "unknown", ""
	}
	if res.StatusCode != http.StatusOK || body.Code != 200 {
		return "failed", ""
	}
	return "accepted", body.Data
}

func controlPushResult(ctx context.Context, client *http.Client, access, receipt string) string {
	endpoint := "https://www.pushplus.plus/api/open/message/sendMessageResult?shortCode=" + url.QueryEscape(receipt)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("access-key", access)
	res, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer res.Body.Close()
	var body struct {
		Code int
		Data struct{ Status int }
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&body) != nil || body.Code != 200 {
		return ""
	}
	switch body.Data.Status {
	case 2:
		return "delivered"
	case 3:
		return "failed"
	default:
		return ""
	}
}
