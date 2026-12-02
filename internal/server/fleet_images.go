package server

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/assets"
	"go.kenn.io/agentsview/internal/fleet"
)

var (
	errImageOffline = errors.New("source device offline")
	errImageBusy    = errors.New("source device is serving another image")
	errImageTimeout = errors.New("source device did not answer")
	errImagePaused  = errors.New("device or source collection is paused")
)

// A click lives only as long as its browser request. There is one transfer per
// device and no backlog for an offline worker to process on its next login.
type fleetImageRelay struct {
	mu      sync.Mutex
	devices map[string]*imageDevice
	closed  bool
}

type imageDevice struct {
	digest string
	jobs   chan fleet.ImageRequest
	gone   chan struct{}
	active *imageTransfer
}

type imageTransfer struct {
	id, media string
	provider  string
	reply     chan imageReply
	done      chan struct{}
	claimed   bool
	ctx       context.Context
	cancel    context.CancelCauseFunc
}

type imageReply struct {
	image *fleet.OriginalImage
	err   error
}

func (b *fleetImageRelay) subscribe(id, digest string) (*imageDevice, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, nil
	}
	if b.devices == nil {
		b.devices = make(map[string]*imageDevice)
	}
	if prior := b.devices[id]; prior != nil {
		if prior.digest == digest {
			return nil, nil
		}
		close(prior.gone) // A new credential replaces the revoked stream.
	}
	device := &imageDevice{digest: digest, jobs: make(chan fleet.ImageRequest), gone: make(chan struct{})}
	b.devices[id] = device
	return device, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.devices[id] == device {
			delete(b.devices, id)
			close(device.gone)
		}
	}
}

func (b *fleetImageRelay) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	for _, device := range b.devices {
		close(device.gone)
	}
	clear(b.devices)
}

func (b *fleetImageRelay) cancelUnallowed(id string, allowed func(string) bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for device, channel := range b.devices {
		if (id == "" || device == id) && channel.active != nil && !allowed(channel.active.provider) {
			channel.active.cancel(errImagePaused)
		}
	}
}

func (b *fleetImageRelay) fetch(ctx context.Context, id, digest, provider, source, cwd string, allowed func() bool) (*fleet.OriginalImage, error) {
	media, ok := assets.MediaTypeForExt(strings.ToLower(path.Ext(strings.ReplaceAll(source, `\`, "/"))))
	if !ok {
		return nil, fleet.ErrImageFormat
	}
	b.mu.Lock()
	if !allowed() {
		b.mu.Unlock()
		return nil, errImagePaused
	}
	device := b.devices[id]
	if device == nil || !strings.EqualFold(device.digest, digest) {
		b.mu.Unlock()
		return nil, errImageOffline
	}
	if device.active != nil {
		b.mu.Unlock()
		return nil, errImageBusy
	}
	lifetime, abort := context.WithCancelCause(ctx)
	t := &imageTransfer{id: rand.Text(), media: media, provider: provider, reply: make(chan imageReply), done: make(chan struct{}), ctx: lifetime, cancel: abort}
	device.active = t
	b.mu.Unlock()
	finish := sync.OnceFunc(func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		device.active = nil
		close(t.done)
		abort(nil)
	})
	wait, cancel := context.WithTimeoutCause(lifetime, 15*time.Second, errImageTimeout)
	defer cancel()
	select {
	case device.jobs <- fleet.ImageRequest{ID: t.id, Path: source, Cwd: cwd}:
	case <-device.gone:
		finish()
		return nil, errImageOffline
	case <-wait.Done():
		finish()
		return nil, context.Cause(wait)
	}
	select {
	case reply := <-t.reply:
		if err := context.Cause(lifetime); err != nil {
			if reply.image != nil {
				_ = reply.image.Body.Close()
			}
			finish()
			return nil, err
		}
		if reply.err != nil {
			finish()
			return nil, reply.err
		}
		body := &relayImageBody{ReadCloser: reply.image.Body, finish: finish}
		stop := context.AfterFunc(lifetime, func() { _ = body.Close() })
		reply.image.Body = &relayImageBody{ReadCloser: body, finish: func() { stop() }}
		return reply.image, nil
	case <-device.gone:
		finish()
		return nil, errImageOffline
	case <-wait.Done():
		finish()
		return nil, context.Cause(wait)
	}
}

type relayImageBody struct {
	io.ReadCloser
	finish func()
}

func (b *relayImageBody) Close() error {
	err := b.ReadCloser.Close()
	b.finish()
	return err
}

func (b *fleetImageRelay) claim(deviceID, digest, id string) *imageTransfer {
	b.mu.Lock()
	defer b.mu.Unlock()
	d := b.devices[deviceID]
	if d == nil || d.digest != digest || d.active == nil || d.active.id != id || d.active.claimed || d.active.ctx.Err() != nil {
		return nil
	}
	d.active.claimed = true
	return d.active
}

func isFleetImageRequest(r *http.Request) bool {
	return r.Method == http.MethodGet && r.URL.Path == fleet.ImageRequestsPath ||
		r.Method == http.MethodPost && r.URL.Path == fleet.ImageResultPath
}

func (s *Server) fleetImageHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !isFleetImageRequest(r) {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	id := r.Header.Get("X-Device-ID")
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	hash := sha256.Sum256([]byte(token))
	digest := hex.EncodeToString(hash[:])
	if r.URL.Path == fleet.ImageResultPath {
		s.receiveFleetImage(w, r, id, digest)
		return
	}
	d, leave := s.imageRelay.subscribe(id, digest)
	if d == nil {
		http.Error(w, "image channel unavailable", http.StatusConflict)
		return
	}
	defer leave()
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	if err := controller.Flush(); err != nil {
		return
	}
	tick := time.NewTicker(25 * time.Second)
	defer tick.Stop()
	enc := json.NewEncoder(w)
	for {
		select {
		case <-r.Context().Done():
			return
		case <-d.gone:
			return
		case job := <-d.jobs:
			if !s.imageRelay.canDispatch(d, job.ID) {
				continue
			}
			_ = controller.SetWriteDeadline(time.Now().Add(35 * time.Second))
			if err := enc.Encode(job); err != nil {
				return
			}
		case <-tick.C:
			_ = controller.SetWriteDeadline(time.Now().Add(35 * time.Second))
			if _, err := io.WriteString(w, "\n"); err != nil {
				return
			}
		}
		if err := controller.Flush(); err != nil {
			return
		}
	}
}

func (b *fleetImageRelay) canDispatch(d *imageDevice, job string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return d.active != nil && d.active.id == job && d.active.ctx.Err() == nil
}

func (s *Server) receiveFleetImage(w http.ResponseWriter, r *http.Request, device, digest string) {
	t := s.imageRelay.claim(device, digest, r.Header.Get(fleet.ImageIDHeader))
	if t == nil {
		http.Error(w, "unknown or expired image request", http.StatusGone)
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(45 * time.Second))
	var reply imageReply
	var reader *bufio.Reader
	var writer *io.PipeWriter
	switch r.Header.Get(fleet.ImageStatusHeader) {
	case "not_found":
		reply.err = os.ErrNotExist
	case "denied":
		reply.err = fleet.ErrImageDenied
	case "ok":
		reply.err = fleet.ErrImageFormat
		if r.ContentLength > 0 && r.ContentLength <= fleet.MaxImageBytes && r.Header.Get("Content-Type") == t.media {
			reader = bufio.NewReader(r.Body)
			header, err := reader.Peek(int(min(r.ContentLength, 512)))
			if err == nil && http.DetectContentType(header) == t.media {
				pr, pw := io.Pipe()
				writer = pw
				reply = imageReply{image: &fleet.OriginalImage{Body: pr, Type: t.media, Size: r.ContentLength}}
				defer pr.Close()
			}
		}
	default:
		reply.err = fleet.ErrImageFormat
	}
	select {
	case t.reply <- reply:
	case <-t.done:
		w.WriteHeader(http.StatusGone)
		return
	case <-t.ctx.Done():
		w.WriteHeader(http.StatusGone)
		return
	case <-r.Context().Done():
		return
	}
	if writer != nil {
		_, err := io.CopyN(writer, reader, r.ContentLength)
		_ = writer.CloseWithError(err)
		if err != nil {
			w.WriteHeader(http.StatusGone)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
