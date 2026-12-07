package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"go.kenn.io/agentsview/internal/fleet"
	"go.kenn.io/agentsview/internal/secrets"
)

type wristPublisher struct {
	origin, token string
	client        *http.Client
	changed       chan struct{}
}

func newWristPublisher(origin, token string) (*wristPublisher, error) {
	if origin == "" && token == "" {
		return nil, nil
	}
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") || (u.Scheme != "https" && !(u.Scheme == "http" && u.Hostname() == "127.0.0.1")) ||
		len(token) < 32 || len(token) > 128 || strings.ContainsAny(token, " \n\t\r") {
		return nil, errors.New("invalid Akari Agent origin or credential")
	}
	return &wristPublisher{origin: u.Scheme + "://" + u.Host, token: token, changed: make(chan struct{}, 1),
		client: &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (w *wristPublisher) wake() {
	select {
	case w.changed <- struct{}{}:
	default:
	}
}

type wristHTTPError int

func (e wristHTTPError) Error() string { return fmt.Sprintf("Akari HTTP %d", int(e)) }

func (w *wristPublisher) post(ctx context.Context, name string, data, dest any) error {
	body, err := json.Marshal(data)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.origin+"/v1/agent/"+name, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+w.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := w.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return wristHTTPError(res.StatusCode)
	}
	var envelope struct {
		OK   bool
		Data json.RawMessage
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 32768)).Decode(&envelope); err != nil {
		return err
	}
	if !envelope.OK {
		return errors.New("Akari rejected the request")
	}
	if dest != nil {
		return json.Unmarshal(envelope.Data, dest)
	}
	return nil
}

func wristDigest(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// Akari limits display strings in UTF-16 code units.
func wristText(s string, maxUnits int) string {
	s = strings.TrimSpace(s)
	count := 0
	for i, r := range s {
		count += utf16.RuneLen(r)
		if count > maxUnits {
			return s[:i]
		}
	}
	return s
}

func makeWristCard(item fleet.ControlAttention, approval fleet.ControlApproval, device string) *fleet.WristCard {
	digest := wristDigest(item.Target.Device, item.ID)
	code := strings.ToUpper(digest[:6])
	subject := item.Target.Project
	if subject == "" {
		subject = item.Target.Provider
	}
	task := "desk-" + wristDigest(item.Target.Device, item.Target.Provider, item.Target.NativeID)[:24]
	w := &fleet.WristCard{ID: "desk-" + digest[:32], Task: task, Code: code, TaskTitle: wristText(device+" · "+subject, 80), Status: "publishing",
		Expires: item.Created.Add(12 * time.Hour).UnixMilli()}
	if item.Expires != nil {
		w.Expires = item.Expires.UnixMilli()
	}
	option := func(id, label, prompt string) fleet.WristChoice {
		return fleet.WristChoice{ID: id, Label: label + " " + code, Prompt: prompt}
	}
	switch item.Kind {
	case "guidance":
		w.CanDictate = true
		w.Title = "指导会话 · " + code
		w.Body = "选一项作为原会话的下一条指令，或用语音说出你的指令。"
		w.Options = []fleet.WristChoice{
			option("summary", "总结进度", "请总结这个会话目前的进度、已完成的工作和待解决的问题。"),
			option("next", "建议下一步", "请根据这个会话的上下文，给出一个最值得先做的下一步，并说明原因。"),
			option("skip", "暂不续接", ""),
		}
	case "question":
		w.Title = "会话提问 · " + code
		w.Expires = approval.Expires.UnixMilli()
		q := approval.Question
		w.Body = "请在 Desk 中查看完整问题并回答。"
		w.Options = []fleet.WristChoice{option("seen", "回 Desk 回答", "")}
		if q.Valid() && len(q.Options) <= 4 {
			lines := []string{q.Text}
			opts := make([]fleet.WristChoice, 0, len(q.Options))
			for i, o := range q.Options {
				number := fmt.Sprint(i + 1)
				lines = append(lines, number+". "+o.Label)
				if o.Description != "" {
					lines = append(lines, o.Description)
				}
				label := o.Label
				if wristText(label, 16) != label {
					label = "选项 " + number
				}
				opts = append(opts, option("pick-"+number, label, o.Label))
			}
			if q.IsOther || len(q.Options) == 0 {
				lines = append(lines, "也可用语音直接回答。")
			}
			body := strings.Join(lines, "\n")
			if wristText(body, 1450) == body && secrets.Redact(body) == body &&
				strings.IndexFunc(body, func(r rune) bool { return (unicode.IsControl(r) && r != '\n') || unicode.In(r, unicode.Cf) }) < 0 {
				w.Body = body
				w.CanDictate = q.IsOther || len(q.Options) == 0
				if len(opts) > 0 {
					w.Options = opts
				}
			}
		}
	case "approval":
		w.Title = "会话审批 · " + code
		w.Expires = approval.Expires.UnixMilli()
		detail := approval.Detail
		unsafeDisplay := strings.IndexFunc(detail, func(r rune) bool { return (unicode.IsControl(r) && r != '\n') || unicode.In(r, unicode.Cf) }) != -1
		if (approval.Kind == "command" || approval.Kind == "file_change") && detail != "" && wristText(detail, 320) == detail &&
			!unsafeDisplay && detail == secrets.Redact(detail) {
			w.Body = detail
			w.Options = []fleet.WristChoice{option("allow", "允许一次", ""), option("deny", "拒绝", "")}
		} else {
			w.Body = "完整操作请在 Desk 中查看并决定。"
			w.Options = []fleet.WristChoice{option("seen", "回 Desk 查看", "")}
		}
	case "native_approval":
		w.Title = "原端请求审批 · " + code
		w.Body = "请回 " + device + " 的原会话查看并处理。"
		w.Options = []fleet.WristChoice{option("seen", "知道了", "")}
	case "failure":
		w.Title = "本轮失败 · " + code
		w.Body = "本轮运行失败。Desk 中有失败原因和原会话记录。"
		w.Options = []fleet.WristChoice{option("seen", "标记已查看", "")}
	}
	w.Summary = wristText(w.TaskTitle+" · "+w.Title, 140)
	return w
}

func (s *Server) wristDeviceLabel(ctx context.Context, device string) string {
	state, err := s.fleetStore(ctx).Snapshot()
	if err == nil && state.Devices[device].Name != "" {
		return state.Devices[device].Name
	}
	return device
}

func (s *Server) wristTarget(ctx context.Context, id, device string) (fleet.ControlTarget, int, error) {
	targets, status, err := s.controlTargets(ctx, id)
	if err != nil {
		return fleet.ControlTarget{}, 0, err
	}
	if !s.ConfigSnapshot().PageEnabled("desk") || controlArchiveBusy(status) {
		return fleet.ControlTarget{}, 0, fleet.ErrControlConflict
	}
	for _, t := range targets {
		if t.Device != device || t.Provider != "codex" || t.Cwd == "" || !controlNativeCodexID.MatchString(t.NativeID) {
			continue
		}
		allowed, err := s.controlProviders(ctx, device)
		if err != nil {
			return t, 0, err
		}
		if !slices.Contains(allowed, t.Provider) || !s.controlRuntime.online(t) {
			return t, 0, fleet.ErrControlConflict
		}
		ordinal, err := s.controlTailOrdinal(ctx, id)
		return t, ordinal, err
	}
	return fleet.ControlTarget{}, 0, fleet.ErrControlConflict
}

func (s *Server) registerWristGuide(route func(string, http.HandlerFunc)) {
	p, err := newWristPublisher(os.Getenv("AKARI_AGENT_URL"), os.Getenv("AKARI_AGENT_TOKEN"))
	if err != nil {
		log.Print(err)
		return
	}
	s.wristPublisher = p
	if p == nil {
		return
	}
	route("POST /api/v1/sessions/{id}/wrist", func(w http.ResponseWriter, r *http.Request) {
		if !s.ConfigSnapshot().PageEnabled("desk") {
			http.NotFound(w, r)
			return
		}
		if r.Context().Value(controlAgentKey) != nil {
			controlError(w, fleet.ErrControlDenied)
			return
		}
		var in struct {
			Device string `json:"device_id"`
			Key    string `json:"idempotency_key"`
		}
		if !readControlBody(w, r, &in) {
			return
		}
		if in.Key == "" || len(in.Key) > 128 || in.Device == "" {
			controlJSON(w, 400, map[string]string{"error": "device_id and idempotency_key required"})
			return
		}
		ctx := r.Context()
		target, ordinal, err := s.wristTarget(ctx, r.PathValue("id"), in.Device)
		if err != nil {
			controlError(w, err)
			return
		}
		now := time.Now().UTC()
		event := fleet.ControlAttention{ID: "guidance-" + wristDigest(target.Device, target.Session, in.Key)[:32], Kind: "guidance", Target: target, Created: now}
		expiry := now.Add(12 * time.Hour)
		event.Expires = &expiry
		event.Wrist = makeWristCard(event, fleet.ControlApproval{}, s.wristDeviceLabel(ctx, in.Device))
		event.Wrist.Ordinal = ordinal
		err = s.controlStore().Use(ctx, true, func(st *fleet.ControlState) error {
			if old, ok := st.Attention[event.ID]; ok {
				event = old
				return nil
			}
			for _, run := range st.Runs {
				if run.Device == target.Device && run.NativeID == target.NativeID && (fleet.ActiveControlRun(run.State) || run.State == "unknown") {
					return fleet.ErrControlConflict
				}
			}
			if st.NativeApprovalPending(target, now) {
				return fleet.ErrControlConflict
			}
			for _, old := range st.Attention {
				if old.Kind == "guidance" && old.Target == target && wristOutstanding(old.Wrist) && now.UnixMilli() < old.Wrist.Expires && old.Wrist.Ordinal == ordinal {
					event = old
					return nil
				}
			}
			st.PutAttention(event)
			return nil
		})
		if err != nil {
			controlError(w, err)
			return
		}
		p.wake()
		controlJSON(w, http.StatusAccepted, event)
	})
}

func wristOutstanding(w *fleet.WristCard) bool {
	return w != nil && (w.Status == "publishing" || w.Status == "sent")
}

type akariReply struct {
	Task   string `json:"task_id"`
	Card   string `json:"card_id"`
	Status string `json:"status"`
	Reply  *struct {
		ID     string `json:"request_id"`
		At     int64  `json:"submitted_at"`
		Kind   string `json:"kind"`
		Choice string `json:"choice_id"`
		Label  string `json:"choice_label"`
		Text   string `json:"reply_text"`
	} `json:"reply"`
}

func (w *wristPublisher) publish(ctx context.Context, c *fleet.WristCard) error {
	if err := w.post(ctx, "tasks", map[string]any{"id": c.Task, "title": c.TaskTitle, "progress": c.Title, "active": true}, nil); err != nil {
		return err
	}
	options := make([]map[string]string, 0, len(c.Options))
	for _, o := range c.Options {
		options = append(options, map[string]string{"id": o.ID, "label": o.Label})
	}
	var out struct {
		ID   string
		Task string `json:"task_id"`
		Mode string `json:"reply_mode"`
	}
	if err := w.post(ctx, "questions", map[string]any{"id": c.ID, "task_id": c.Task, "short_code": c.Code, "title": c.Title,
		"summary": c.Summary, "body": c.Body, "options": options, "expires_at": c.Expires, "reply_mode": "publisher"}, &out); err != nil {
		return err
	}
	if out.ID != c.ID || out.Task != c.Task || out.Mode != "publisher" {
		return errors.New("Akari card identity mismatch")
	}
	return nil
}

func (s *Server) startWrist(ctx context.Context) func() {
	w := s.wristPublisher
	if w == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		delay := time.Duration(0)
		for {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-w.changed:
				timer.Stop()
			case <-timer.C:
			}
			active, err := s.flushWrist(ctx, w)
			delay = 2 * time.Minute
			if active {
				delay = 4 * time.Second
			}
			if err != nil && ctx.Err() == nil {
				log.Printf("Desk wrist exchange: %v", err)
				delay = 15 * time.Second
			}
		}
	}()
	return func() { cancel(); <-done }
}

func (s *Server) flushWrist(ctx context.Context, w *wristPublisher) (bool, error) {
	if !s.ConfigSnapshot().PageEnabled("desk") {
		return false, nil
	}
	now := time.Now().UTC()
	var events []fleet.ControlAttention
	err := s.controlStore().Use(ctx, false, func(st *fleet.ControlState) error {
		for _, entry := range st.Attention {
			if entry.Target.Provider != "codex" || !s.controlProviderEnabled(entry.Target.Provider) {
				continue
			}
			if entry.Wrist == nil {
				if entry.Acknowledged || entry.Created.Before(now.Add(-12*time.Hour)) || (entry.Expires != nil && !now.Before(*entry.Expires)) {
					continue
				}
				a := st.Approvals[entry.Approval]
				if entry.Approval != "" && (a.State != "pending" || !now.Before(a.Expires)) {
					continue
				}
				if !slices.Contains([]string{"failure", "approval", "native_approval", "question"}, entry.Kind) {
					continue
				}
			} else if !wristOutstanding(entry.Wrist) {
				continue
			}
			events = append(events, entry)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	slices.SortFunc(events, func(a, b fleet.ControlAttention) int { return a.Created.Compare(b.Created) })
	var firstErr error
	for _, e := range events {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := s.exchangeWrist(ctx, w, e); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return len(events) > 0, firstErr
}

func (s *Server) exchangeWrist(ctx context.Context, w *wristPublisher, entry fleet.ControlAttention) error {
	allowed, err := s.controlProviders(ctx, entry.Target.Device)
	if err != nil {
		return err
	}
	if !slices.Contains(allowed, entry.Target.Provider) {
		return nil
	}
	if entry.Wrist == nil {
		target := s.attentionTarget(ctx, entry)
		device := s.wristDeviceLabel(ctx, target.Device)
		err = s.controlStore().Use(ctx, true, func(st *fleet.ControlState) error {
			entry = st.Attention[entry.ID]
			if entry.Wrist == nil {
				entry.Target = target
				entry.Wrist = makeWristCard(entry, st.Approvals[entry.Approval], device)
				st.PutAttention(entry)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	c := entry.Wrist
	if !wristOutstanding(c) {
		return nil
	}
	if time.Now().UnixMilli() >= c.Expires {
		return s.finishWrist(ctx, entry.ID, "expired", "", "", nil)
	}
	if entry.Acknowledged {
		return s.finishWrist(ctx, entry.ID, "closed", "", "", nil)
	}
	if entry.Approval != "" {
		closed := false
		if err := s.controlStore().Use(ctx, false, func(st *fleet.ControlState) error {
			closed = st.Approvals[entry.Approval].State != "pending"
			return nil
		}); err != nil {
			return err
		}
		if closed {
			return s.finishWrist(ctx, entry.ID, "closed", "", "", nil)
		}
	}
	if c.Status == "publishing" {
		err := w.publish(ctx, c)
		var httpErr wristHTTPError
		if errors.As(err, &httpErr) && (httpErr == 400 || httpErr == 409 || httpErr == 410) {
			return s.finishWrist(ctx, entry.ID, "failed", "", err.Error(), nil)
		}
		if err != nil {
			return err
		}
		return s.finishWrist(ctx, entry.ID, "sent", "", "", nil)
	}
	var reply akariReply
	if err := w.post(ctx, "card-reply", map[string]any{"task_id": c.Task, "card_id": c.ID, "wait_seconds": 0}, &reply); err != nil {
		return err
	}
	if reply.Card != c.ID || reply.Task != c.Task {
		return errors.New("Akari reply identity mismatch")
	}
	switch reply.Status {
	case "pending":
		return nil
	case "closed", "expired":
		return s.finishWrist(ctx, entry.ID, reply.Status, "", "", nil)
	case "answered":
		if reply.Reply == nil || reply.Reply.ID == "" || reply.Reply.At < entry.Created.UnixMilli() || reply.Reply.At >= c.Expires {
			return s.finishWrist(ctx, entry.ID, "stale", "", "", nil)
		}
		return s.applyWristReply(ctx, entry, reply)
	default:
		return errors.New("unrecognized Akari reply status")
	}
}

func (s *Server) finishWrist(ctx context.Context, id, status, replyID, note string, apply func(*fleet.ControlState, *fleet.ControlAttention) error) error {
	return s.controlStore().Use(ctx, true, func(st *fleet.ControlState) error {
		a, ok := st.Attention[id]
		if !ok || !wristOutstanding(a.Wrist) {
			return nil
		}
		a.Wrist.Status, a.Wrist.Request, a.Wrist.Note = status, replyID, note
		if apply != nil {
			if err := apply(st, &a); err != nil {
				return err
			}
		}
		st.PutAttention(a)
		return nil
	})
}

func (s *Server) applyWristReply(ctx context.Context, entry fleet.ControlAttention, response akariReply) error {
	r := response.Reply
	key, prompt := "", ""
	switch r.Kind {
	case "choice":
		for _, o := range entry.Wrist.Options {
			if o.ID == r.Choice && o.Label == r.Label {
				key, prompt = o.ID, o.Prompt
				break
			}
		}
	case "voice":
		if entry.Wrist.CanDictate && (entry.Kind == "guidance" || entry.Kind == "question") && strings.TrimSpace(r.Text) != "" && len(r.Text) <= 2048 {
			key, prompt = "voice", r.Text
		}
	}
	if key == "" {
		return s.finishWrist(ctx, entry.ID, "ignored", r.ID, "", nil)
	}
	queued := false
	err := s.finishWrist(ctx, entry.ID, "applied", r.ID, "", func(st *fleet.ControlState, a *fleet.ControlAttention) error {
		now := time.Now().UTC()
		allowed, err := s.controlProviders(ctx, a.Target.Device)
		if err != nil {
			return err
		}
		if !s.ConfigSnapshot().PageEnabled("desk") || !slices.Contains(allowed, a.Target.Provider) || now.UnixMilli() >= a.Wrist.Expires {
			a.Wrist.Status = "stale"
			return nil
		}
		if key == "voice" {
			a.Wrist.Reply = prompt
		} else {
			a.Wrist.Reply = r.Label
		}
		switch a.Kind {
		case "guidance":
			if key == "skip" {
				a.Wrist.Status = "skipped"
				return nil
			}
			target, ordinal, err := s.wristTarget(ctx, a.Target.Session, a.Target.Device)
			if err != nil && !errors.Is(err, fleet.ErrControlConflict) && !errors.Is(err, fleet.ErrControlMissing) {
				return err
			}
			if err != nil || target != a.Target || ordinal != a.Wrist.Ordinal {
				a.Wrist.Status = "stale"
				return nil
			}
			for _, run := range st.Runs {
				if run.Device == target.Device && run.NativeID == target.NativeID && run.Updated.After(a.Created) {
					a.Wrist.Status = "stale"
					return nil
				}
			}
			run, err := st.Enqueue(target, fleet.TurnRequest{Prompt: prompt, Key: a.Wrist.ID, Device: target.Device}, "akari", &ordinal, now)
			if err != nil {
				a.Wrist.Status = "stale"
				return nil
			}
			a.Run = run.ID
			queued = true
		case "approval", "question":
			if key == "seen" {
				return nil
			}
			approval := st.Approvals[a.Approval]
			if approval.Run != a.Run || approval.State != "pending" || !s.controlRuntime.approvalLive(approval.ID, now) {
				a.Wrist.Status = "stale"
				return nil
			}
			if a.Kind == "question" {
				_, err = st.Answer(approval.ID, prompt, "akari", now)
			} else {
				_, err = st.Decide(approval.ID, key, "akari", now)
			}
			if err != nil {
				a.Wrist.Status = "stale"
			}
		case "failure":
			a.Acknowledged = true
		}
		return nil
	})
	if err == nil && queued {
		s.controlRuntime.signal()
	}
	return err
}
