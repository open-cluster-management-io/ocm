package grpc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"k8s.io/klog/v2"
)

const defaultCABundleWatchInterval = time.Minute

type caBundleSnapshot struct {
	certPool *x509.CertPool
	bundle   []byte
	hash     string
}

// CABundleWatcher keeps an x509 certificate pool synchronized with a CA bundle file.
type CABundleWatcher struct {
	ctx           context.Context
	path          string
	watchInterval time.Duration
	snapshot      atomic.Pointer[caBundleSnapshot]
	fsWatcher     *fsnotify.Watcher
	parseSnapshot func(path string, caPEM []byte, hash string) (*caBundleSnapshot, error)
}

// NewCABundleWatcher loads and validates path synchronously before starting any
// background file monitoring.
func NewCABundleWatcher(ctx context.Context, path string, watchInterval time.Duration) (*CABundleWatcher, error) {
	snapshot, err := readCABundleSnapshot(path)
	if err != nil {
		return nil, err
	}

	if watchInterval <= 0 {
		watchInterval = defaultCABundleWatchInterval
	}

	watcher := &CABundleWatcher{
		ctx:           ctx,
		path:          path,
		watchInterval: watchInterval,
		parseSnapshot: parseCABundleSnapshot,
	}
	watcher.snapshot.Store(snapshot)

	fsWatcher, err := fsnotify.NewWatcher()
	if err != nil {
		klog.Warningf("Failed to create CA bundle file watcher; using polling only: %v", err)
	} else {
		if err := fsWatcher.Add(filepath.Dir(path)); err != nil {
			klog.Warningf("Failed to watch CA bundle parent directory %q; using polling only: %v",
				filepath.Dir(path), err)
			_ = fsWatcher.Close()
		} else {
			watcher.fsWatcher = fsWatcher
		}
	}

	go watcher.run()
	return watcher, nil
}

// CertPool returns the current certificate pool without taking a lock.
func (w *CABundleWatcher) CertPool() *x509.CertPool {
	snapshot := w.snapshot.Load()
	if snapshot == nil {
		return nil
	}
	return snapshot.certPool
}

// CABundle returns a defensive copy of the current PEM bundle and its lower-case
// hexadecimal SHA-256 digest.
func (w *CABundleWatcher) CABundle() ([]byte, string) {
	snapshot := w.snapshot.Load()
	if snapshot == nil {
		return nil, ""
	}
	return bytes.Clone(snapshot.bundle), snapshot.hash
}

func (w *CABundleWatcher) run() {
	defer func() {
		if w.fsWatcher != nil {
			_ = w.fsWatcher.Close()
		}
	}()

	ticker := time.NewTicker(w.watchInterval)
	defer ticker.Stop()

	for {
		select {
		case <-w.ctx.Done():
			return
		case <-ticker.C:
			w.reload()
		case _, ok := <-w.events():
			if !ok {
				w.fsWatcher = nil
				continue
			}
			w.reload()
		case err, ok := <-w.errors():
			if !ok {
				w.fsWatcher = nil
				continue
			}
			klog.FromContext(w.ctx).Error(err, "CA bundle file watcher error")
		}
	}
}

func (w *CABundleWatcher) events() <-chan fsnotify.Event {
	if w.fsWatcher == nil {
		return nil
	}
	return w.fsWatcher.Events
}

func (w *CABundleWatcher) errors() <-chan error {
	if w.fsWatcher == nil {
		return nil
	}
	return w.fsWatcher.Errors
}

func (w *CABundleWatcher) reload() {
	current := w.snapshot.Load()
	if current == nil {
		return
	}

	caPEM, err := os.ReadFile(w.path)
	if err != nil {
		klog.FromContext(w.ctx).Error(err, "Failed to reload CA bundle; retaining previous snapshot", "path", w.path)
		return
	}

	hash := hashCABundle(caPEM)
	if hash == current.hash {
		return
	}

	parse := w.parseSnapshot
	if parse == nil {
		parse = parseCABundleSnapshot
	}
	next, err := parse(w.path, caPEM, hash)
	if err != nil {
		klog.FromContext(w.ctx).Error(err, "Failed to reload CA bundle; retaining previous snapshot", "path", w.path)
		return
	}
	w.snapshot.Store(next)
}

func readCABundleSnapshot(path string) (*caBundleSnapshot, error) {
	caPEM, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read CA bundle %q: %w", path, err)
	}

	return parseCABundleSnapshot(path, caPEM, hashCABundle(caPEM))
}

func hashCABundle(caPEM []byte) string {
	hash := sha256.Sum256(caPEM)
	return hex.EncodeToString(hash[:])
}

func parseCABundleSnapshot(path string, caPEM []byte, hash string) (*caBundleSnapshot, error) {
	certPool := x509.NewCertPool()
	if ok := certPool.AppendCertsFromPEM(caPEM); !ok {
		return nil, fmt.Errorf("parse CA bundle %q: no valid certificates", path)
	}

	return &caBundleSnapshot{
		certPool: certPool,
		bundle:   bytes.Clone(caPEM),
		hash:     hash,
	}, nil
}
