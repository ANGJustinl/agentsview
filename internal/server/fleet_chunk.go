package server

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/agentsview/internal/fleet"
)

func (s *Server) receiveFleetChunk(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.db.ReadOnly() || !s.fleetUploadAllowed(r) {
		http.Error(w, "collection policy changed", http.StatusForbidden)
		return
	}
	q := r.URL.Query()
	id, digest := r.Header.Get("X-Device-ID"), q.Get("upload")
	hashBytes, hashErr := hex.DecodeString(digest)
	total, sizeErr := strconv.ParseInt(q.Get("size"), 10, 64)
	offset, offsetErr := strconv.ParseInt(q.Get("offset"), 10, 64)
	if hashErr != nil || len(hashBytes) != sha256.Size || sizeErr != nil ||
		offsetErr != nil || total <= 0 || total > fleet.CollectionResumableLimit ||
		offset < 0 || offset > total || r.ContentLength < 0 ||
		r.ContentLength > min(fleet.CollectionChunkLimit, total-offset) {
		http.Error(w, "invalid collection chunk", http.StatusBadRequest)
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(time.Minute))
	identity := strings.Join([]string{id, r.Header.Get(fleet.CollectionProviderHeader), r.Header.Get(fleet.CollectionRevisionHeader)}, "\n")
	scope := sha256.Sum256([]byte(identity))
	dataDir := s.ConfigSnapshot().DataDir
	root := filepath.Join(dataDir, "fleet-input", "chunks", hex.EncodeToString(scope[:]))
	if err := os.MkdirAll(root, 0700); err != nil {
		http.Error(w, "collection storage unavailable", http.StatusServiceUnavailable)
		return
	}
	path := filepath.Join(root, hex.EncodeToString(hashBytes)+"-"+strconv.FormatInt(total, 10))
	lock := flock.New(path + ".lock")
	locked, err := lock.TryLock()
	if err != nil || !locked {
		http.Error(w, "collection upload busy", http.StatusServiceUnavailable)
		return
	}
	defer lock.Close()
	if _, err := os.Stat(path + ".done"); err == nil {
		s.settingsApplyMu.Lock()
		defer s.settingsApplyMu.Unlock()
		if !s.fleetUploadAllowed(r) {
			http.Error(w, "collection policy changed", http.StatusForbidden)
			return
		}
		// A previous finalization may have saved the receipt but lost its
		// reply. Discard its spool before retrying the acknowledgement.
		if err := syncFleetStoragePath(root, dataDir); err != nil {
			http.Error(w, "collection storage unavailable", http.StatusServiceUnavailable)
			return
		}
		removeFleetChunkSpool(path)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	part, err := os.OpenFile(path+".part", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		http.Error(w, "collection storage unavailable", http.StatusServiceUnavailable)
		return
	}
	defer part.Close()
	current, err := part.Seek(0, io.SeekEnd)
	if err != nil {
		http.Error(w, "collection storage unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set(fleet.CollectionOffsetHeader, strconv.FormatInt(current, 10))
	if current != offset {
		w.WriteHeader(http.StatusConflict)
		return
	}
	if r.ContentLength == 0 && current < total {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if current < total {
		n, err := io.CopyN(part, ctxio.Reader{Context: r.Context(), Reader: r.Body}, r.ContentLength)
		if err != nil || part.Sync() != nil || current == 0 && syncFleetStoragePath(root, dataDir) != nil {
			_ = part.Truncate(current)
			http.Error(w, "collection chunk was not saved", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set(fleet.CollectionOffsetHeader, strconv.FormatInt(current+n, 10))
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if err := verifyFleetChunk(r, part, digest); err != nil {
		if errors.Is(err, errFleetChunkDigest) {
			_ = part.Truncate(0)
			w.Header().Set(fleet.CollectionOffsetHeader, "0")
			http.Error(w, "collection upload checksum mismatch", http.StatusUnprocessableEntity)
		} else {
			http.Error(w, "collection could not be verified", http.StatusServiceUnavailable)
		}
		return
	}
	final := r.Clone(r.Context())
	final.Body = part
	final.ContentLength = total
	final.Header.Set("Content-Type", "multipart/form-data; boundary="+fleet.CollectionMultipartBoundary)
	saved := false
	s.receiveFleetBatch(&fleetChunkReceipt{ResponseWriter: w, save: func() error {
		// Install the receipt before confirming completion to the device.
		file, err := os.OpenFile(path+".done", os.O_WRONLY|os.O_CREATE, 0600)
		if err != nil {
			return err
		}
		err = errors.Join(file.Sync(), file.Close(), syncFleetStoragePath(root, dataDir))
		saved = err == nil
		return err
	}}, final, fleet.CollectionResumableLimit)
	if saved {
		_ = part.Close()
		removeFleetChunkSpool(path)
	}
}

func removeFleetChunkSpool(path string) {
	_ = os.Remove(path + ".part")
}

var errFleetChunkDigest = errors.New("collection upload checksum mismatch")

func verifyFleetChunk(r *http.Request, file *os.File, digest string) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, ctxio.Reader{Context: r.Context(), Reader: file}); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != strings.ToLower(digest) {
		return errFleetChunkDigest
	}
	_, err := file.Seek(0, io.SeekStart)
	return err
}

type fleetChunkReceipt struct {
	http.ResponseWriter
	save func() error
}

func (w *fleetChunkReceipt) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *fleetChunkReceipt) WriteHeader(status int) {
	if status == http.StatusNoContent && w.save() != nil {
		status = http.StatusServiceUnavailable
	}
	w.ResponseWriter.WriteHeader(status)
}
