package cert

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
)

const workItemKey = "key"

type ReloadCerts func() (*CertConfig, error)

type Connection interface {
	Close() error
}

type reloadFunc func(*tls.CertificateRequestInfo) (*tls.Certificate, error)

// DynamicTLSConfig provides TLS configuration whose root certificate pool can be reloaded.
type DynamicTLSConfig struct {
	baseConfig *tls.Config
	rootCAs    atomic.Pointer[x509.CertPool]

	reload       ReloadCerts
	conn         Connection
	certLoader   *certificateCache
	clientCertMu sync.RWMutex
	clientCert   *tls.Certificate

	reloadMu  sync.Mutex
	caMu      sync.RWMutex
	caData    []byte
	lastCheck atomic.Int64

	cancel   context.CancelFunc
	stopOnce sync.Once
	done     chan struct{}
}

// CertCallbackRefreshDuration controls how frequently certificate callbacks reload.
// Default is 5 minutes.
//
// NOTE: This can be overridden via the environment variable
//
//	CERT_CALLBACK_REFRESH_DURATION **for testing only**.
//	Do NOT rely on this environment variable in production.
var CertCallbackRefreshDuration = 5 * time.Minute

func init() {
	// TEST-ONLY OVERRIDE:
	// Allow integration tests to reduce reload intervals by setting
	// CERT_CALLBACK_REFRESH_DURATION to a valid Go duration string (e.g., "10s").
	//
	// If the variable is not set or is invalid, the default (5m) is preserved.
	if v := os.Getenv("CERT_CALLBACK_REFRESH_DURATION"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			// Optional: log or print a warning
			klog.Warningf("invalid CERT_CALLBACK_REFRESH_DURATION (%q): %v, using default\n", v, err)
			return
		}
		CertCallbackRefreshDuration = d
	}
}

// NewDynamicTLSConfig creates a TLS configuration that reloads CA data while ctx is active.
func NewDynamicTLSConfig(ctx context.Context, certs CertConfig, reload ReloadCerts, conn Connection) (*DynamicTLSConfig, error) {
	certPool, err := loadRootCAs(certs.CAData)
	if err != nil {
		return nil, err
	}

	config := &DynamicTLSConfig{
		baseConfig: &tls.Config{
			MinVersion: tls.VersionTLS13,
			MaxVersion: tls.VersionTLS13,
		},
		reload: reload,
		conn:   conn,
		caData: append([]byte(nil), certs.CAData...),
		done:   make(chan struct{}),
	}
	config.rootCAs.Store(certPool)
	config.lastCheck.Store(time.Now().UnixNano())

	bootstrapFailed := false
	if certs.HasCerts() {
		initialClientCert, err := tls.X509KeyPair(certs.ClientCertData, certs.ClientKeyData)
		if err != nil {
			return nil, err
		}
		initialCert := initialClientCert
		config.clientCert = &initialCert

		if reload == nil {
			config.baseConfig.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				return cloneTLSCertificate(&initialCert), nil
			}
		} else {
			config.certLoader = newCertificateCacheWithFallback(reload, &initialCert)
			config.baseConfig.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				return config.certLoader.getClientCertificate()
			}

			reloadedConfig, clientCert, err := config.certLoader.current.config, config.certLoader.current.cert, config.certLoader.current.err
			if err == nil && reloadedConfig != nil {
				if !bytes.Equal(config.caData, reloadedConfig.CAData) {
					if len(config.caData) > 0 && len(reloadedConfig.CAData) == 0 {
						bootstrapFailed = true
					} else if certPool, caErr := loadRootCAs(reloadedConfig.CAData); caErr == nil {
						config.rootCAs.Store(certPool)
						config.caData = append([]byte(nil), reloadedConfig.CAData...)
					} else {
						bootstrapFailed = true
					}
				}
				if clientCert != nil {
					config.clientCert = clientCert
				}
			} else {
				bootstrapFailed = true
			}
		}
	}

	if reload == nil {
		close(config.done)
		return config, nil
	}

	rotatorCtx, cancel := context.WithCancel(ctx)
	config.cancel = cancel
	go config.runRotator(rotatorCtx, bootstrapFailed)
	return config, nil
}

// Snapshot returns a TLS configuration using the latest valid root certificate pool.
func (d *DynamicTLSConfig) Snapshot() *tls.Config {
	d.refreshIfDue()
	config := d.baseConfig.Clone()
	config.RootCAs = d.rootCAs.Load()
	return config
}

// Close stops the background rotator and waits for it to exit.
func (d *DynamicTLSConfig) Close() {
	d.stopOnce.Do(func() {
		if d.cancel != nil {
			d.cancel()
		}
	})
	<-d.done
}

func (d *DynamicTLSConfig) runRotator(ctx context.Context, retryFirst bool) {
	defer utilruntime.HandleCrash()
	defer close(d.done)

	interval := CertCallbackRefreshDuration
	if interval <= 0 {
		interval = 5 * time.Minute
	}

	retryDelay := time.Second
	if retryDelay > interval {
		retryDelay = interval
	}

	initialDelay := interval
	if retryFirst {
		initialDelay = retryDelay
	}

	timer := time.NewTimer(initialDelay)
	defer timer.Stop()

	currentBackoff := retryDelay
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if d.refresh(ctx, true, true) {
				currentBackoff = retryDelay
				timer.Reset(interval)
			} else {
				nextDelay := currentBackoff
				if nextDelay > interval {
					nextDelay = interval
				}
				timer.Reset(nextDelay)
				if currentBackoff < interval {
					currentBackoff *= 2
					if currentBackoff > interval {
						currentBackoff = interval
					}
				}
			}
		}
	}
}

func (d *DynamicTLSConfig) refresh(ctx context.Context, reportErrors, closeOnClientCertChange bool) bool {
	d.reloadMu.Lock()
	defer d.reloadMu.Unlock()
	d.lastCheck.Store(time.Now().UnixNano())

	var (
		reloaded   *CertConfig
		clientCert *tls.Certificate
		err        error
	)
	if d.certLoader != nil {
		reloaded, clientCert, err = d.certLoader.forceReload()
	} else {
		reloaded, err = d.reload()
	}
	ok := err == nil
	if err != nil {
		if reportErrors {
			klog.FromContext(ctx).Error(err, "failed to reload TLS certificates")
		}
		if reloaded == nil {
			return false
		}
	}

	if reloaded != nil {
		d.caMu.RLock()
		hadPinnedCA := len(d.caData) > 0
		caChanged := !bytes.Equal(d.caData, reloaded.CAData)
		d.caMu.RUnlock()

		if caChanged {
			if hadPinnedCA && len(reloaded.CAData) == 0 {
				ok = false
				if reportErrors {
					klog.FromContext(ctx).Error(fmt.Errorf("reloaded CA data is empty"), "failed to load reloaded CA, retaining previous root certificates")
				}
			} else {
				certPool, caErr := loadRootCAs(reloaded.CAData)
				if caErr != nil {
					ok = false
					if reportErrors {
						klog.FromContext(ctx).Error(caErr, "failed to load reloaded CA, retaining previous root certificates")
					}
				} else {
					d.caMu.Lock()
					d.rootCAs.Store(certPool)
					d.caData = append([]byte(nil), reloaded.CAData...)
					d.caMu.Unlock()
				}
			}
		}
	}

	if !closeOnClientCertChange || err != nil || d.certLoader == nil || clientCert == nil {
		return ok
	}

	d.clientCertMu.RLock()
	haveCert := d.clientCert != nil
	changed := haveCert && !certsEqual(d.clientCert, clientCert)
	d.clientCertMu.RUnlock()
	if !changed {
		if !haveCert {
			d.clientCertMu.Lock()
			d.clientCert = clientCert
			d.clientCertMu.Unlock()
		}
		return ok
	}

	d.clientCertMu.Lock()
	d.clientCert = clientCert
	d.clientCertMu.Unlock()

	if d.conn == nil {
		if reportErrors {
			klog.FromContext(ctx).Error(fmt.Errorf("no connection close function set"), "client certificate rotator cannot close connections")
		}
		return ok
	}
	if err := d.conn.Close(); err != nil {
		klog.FromContext(ctx).Error(err, "failed to close client connection after certificate rotation")
	}
	return ok
}

func (d *DynamicTLSConfig) refreshIfDue() {
	if d.reload == nil {
		return
	}

	now := time.Now().UnixNano()
	last := d.lastCheck.Load()
	if now-last <= int64(time.Second) {
		return
	}
	if d.lastCheck.CompareAndSwap(last, now) {
		d.refresh(context.Background(), false, false)
	}
}

type clientCertRotating struct {
	sync.RWMutex

	clientCert *tls.Certificate

	reload reloadFunc
	conn   Connection

	// queue only ever has one item, but it has nice error handling backoff/retry semantics
	queue workqueue.TypedRateLimitingInterface[string]
}

func StartClientCertRotating(reload reloadFunc, conn Connection) {
	r := &clientCertRotating{
		reload: reload,
		conn:   conn,
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{
				Name: "ClientCertRotator",
			}),
	}

	go r.run(context.Background())
}

// run starts the controller and blocks until context is closed.
func (c *clientCertRotating) run(ctx context.Context) {
	defer utilruntime.HandleCrash()
	defer c.queue.ShutDown()

	logger := klog.FromContext(ctx)

	logger.V(3).Info("Starting client certificate rotation controller")
	defer logger.V(3).Info("Shutting down client certificate rotation controller")

	go wait.UntilWithContext(ctx, c.runWorker, time.Second)

	go func() {
		if err := wait.PollUntilContextCancel(
			ctx,
			CertCallbackRefreshDuration,
			true,
			func(ctx context.Context) (bool, error) {
				c.queue.Add(workItemKey)
				return false, nil
			},
		); err != nil {
			utilruntime.HandleError(fmt.Errorf("unable to poll client certs: %w", err))
		}
	}()

	<-ctx.Done()
}

func (c *clientCertRotating) runWorker(ctx context.Context) {
	for c.processNextWorkItem(ctx) {
	}
}

func (c *clientCertRotating) processNextWorkItem(ctx context.Context) bool {
	dsKey, quit := c.queue.Get()
	if quit {
		return false
	}
	defer c.queue.Done(dsKey)

	err := c.loadClientCert(ctx)
	if err == nil {
		c.queue.Forget(dsKey)
		return true
	}

	utilruntime.HandleError(fmt.Errorf("%v failed with : %v", dsKey, err))
	c.queue.AddRateLimited(dsKey)

	return true
}

// loadClientCert calls the callback and rotates connections if needed
func (c *clientCertRotating) loadClientCert(ctx context.Context) error {
	logger := klog.FromContext(ctx)
	cert, err := c.reload(nil)
	if err != nil {
		return err
	}

	// check to see if we have a change. If the values are the same, do nothing.
	c.RLock()
	haveCert := c.clientCert != nil
	if certsEqual(c.clientCert, cert) {
		c.RUnlock()
		return nil
	}
	c.RUnlock()

	c.Lock()
	c.clientCert = cert
	c.Unlock()

	// The first certificate requested is not a rotation that is worth closing connections for
	if !haveCert {
		return nil
	}

	if c.conn == nil {
		return fmt.Errorf("no connection close function set")
	}

	logger.V(1).Info("certificate rotation detected, shutting down client connections to start using new credentials")
	c.conn.Close()

	return nil
}

// certsEqual compares tls Certificates, ignoring the Leaf which may get filled in dynamically
func certsEqual(left, right *tls.Certificate) bool {
	if left == nil || right == nil {
		return left == right
	}

	if !byteMatrixEqual(left.Certificate, right.Certificate) {
		return false
	}

	if !reflect.DeepEqual(left.PrivateKey, right.PrivateKey) {
		return false
	}

	if !byteMatrixEqual(left.SignedCertificateTimestamps, right.SignedCertificateTimestamps) {
		return false
	}

	if !bytes.Equal(left.OCSPStaple, right.OCSPStaple) {
		return false
	}

	return true
}

func byteMatrixEqual(left, right [][]byte) bool {
	if len(left) != len(right) {
		return false
	}

	for i := range left {
		if !bytes.Equal(left[i], right[i]) {
			return false
		}
	}
	return true
}

type certificateCacheEntry struct {
	config *CertConfig
	cert   *tls.Certificate
	err    error
	birth  time.Time
}

// isStale returns true when this cache entry is too old to be usable
func (c *certificateCacheEntry) isStale() bool {
	return time.Since(c.birth) > time.Second
}

func newCertificateCacheEntry(reload ReloadCerts) certificateCacheEntry {
	certs, err := reload()
	if err != nil {
		return certificateCacheEntry{err: err, birth: time.Now()}
	}

	cert, err := tls.X509KeyPair(certs.ClientCertData, certs.ClientKeyData)
	if err != nil {
		return certificateCacheEntry{config: certs, err: err, birth: time.Now()}
	}
	return certificateCacheEntry{config: certs, cert: &cert, birth: time.Now()}
}

type certificateCache struct {
	reload ReloadCerts

	mu            sync.RWMutex
	current       certificateCacheEntry
	lastValidCert *tls.Certificate
}

func newCertificateCache(reload ReloadCerts) *certificateCache {
	return newCertificateCacheWithFallback(reload, nil)
}

func newCertificateCacheWithFallback(reload ReloadCerts, initialCert *tls.Certificate) *certificateCache {
	cache := &certificateCache{
		reload:        reload,
		lastValidCert: initialCert,
	}
	cache.updateLocked(newCertificateCacheEntry(reload))
	return cache
}

func (c *certificateCache) updateLocked(entry certificateCacheEntry) {
	c.current = entry
	if entry.err == nil && entry.cert != nil {
		c.lastValidCert = entry.cert
	}
}

func cloneTLSCertificate(cert *tls.Certificate) *tls.Certificate {
	if cert == nil {
		return nil
	}
	certCopy := *cert
	return &certCopy
}

func (c *certificateCache) getCertificate() (*tls.Certificate, error) {
	_, cert, err := c.load()
	return cert, err
}

func (c *certificateCache) getClientCertificate() (*tls.Certificate, error) {
	c.mu.RLock()
	if !c.current.isStale() {
		cert, err := c.current.cert, c.current.err
		if (err != nil || cert == nil) && c.lastValidCert != nil {
			cert, err = c.lastValidCert, nil
		}
		c.mu.RUnlock()
		return cloneTLSCertificate(cert), err
	}
	c.mu.RUnlock()

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current.isStale() {
		c.updateLocked(newCertificateCacheEntry(c.reload))
	}
	cert, err := c.current.cert, c.current.err
	if (err != nil || cert == nil) && c.lastValidCert != nil {
		cert, err = c.lastValidCert, nil
	}
	return cloneTLSCertificate(cert), err
}

func (c *certificateCache) load() (*CertConfig, *tls.Certificate, error) {
	c.mu.RLock()
	if !c.current.isStale() {
		current := c.current
		c.mu.RUnlock()
		return current.config, current.cert, current.err
	}
	c.mu.RUnlock()

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current.isStale() {
		c.updateLocked(newCertificateCacheEntry(c.reload))
	}
	return c.current.config, c.current.cert, c.current.err
}

func (c *certificateCache) forceReload() (*CertConfig, *tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.updateLocked(newCertificateCacheEntry(c.reload))
	return c.current.config, c.current.cert, c.current.err
}

// CachingCertificateLoader ensures that we don't hammer the filesystem when opening many connections
// the underlying cert files are read at most once every second
func CachingCertificateLoader(reload ReloadCerts) func() (*tls.Certificate, error) {
	cache := newCertificateCache(reload)
	return cache.getCertificate
}

// AutoLoadTLSConfig returns a TLS configuration for the given CA, client certificate, key files
// that can be used to establish a TLS connection.
// If CA is not provided, the system cert pool will be used.
// If client certificate and key are provided, they will be used for client authentication.
// And a goroutine will be started to periodically refresh client certificates for this connection.
func AutoLoadTLSConfig(certs CertConfig, reload ReloadCerts, conn Connection) (*tls.Config, error) {
	certPool, err := loadRootCAs(certs.CAData)
	if err != nil {
		return nil, err
	}

	tlsConfig := &tls.Config{
		RootCAs:    certPool,
		MinVersion: tls.VersionTLS13,
		MaxVersion: tls.VersionTLS13,
	}

	if len(certs.ClientCertData) != 0 && len(certs.ClientKeyData) != 0 {
		certificateLoader := CachingCertificateLoader(reload)
		// Set client certificate and key getter for tls config
		tlsConfig.GetClientCertificate = func(cri *tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return certificateLoader()
		}
		// Start a goroutine to periodically refresh client certificates for this connection
		StartClientCertRotating(tlsConfig.GetClientCertificate, conn)
	}

	return tlsConfig, nil
}

var loadRootCAs = rootCAs

// rootCAs returns a cert pool to verify the TLS connection.
// If the ca is not provided, the default system certificate pool will be returned
// If the ca is provided, the provided CA will be appended to the system certificate pool
func rootCAs(ca []byte) (*x509.CertPool, error) {
	certPool, err := x509.SystemCertPool()
	if err != nil {
		return nil, err
	}

	if len(ca) == 0 {
		klog.Warningf("CA is not provided, TLS connection will be verified with the system cert pool")
		return certPool, nil
	}

	if ok := certPool.AppendCertsFromPEM(ca); !ok {
		return nil, fmt.Errorf("invalid CA")
	}

	return certPool, nil
}
