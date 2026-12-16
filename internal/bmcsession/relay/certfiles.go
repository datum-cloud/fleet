package relay

import (
	"crypto/tls"
	"os"
	"sync"
	"time"
)

// CertificateFiles serves the relay's outer TLS certificate from a PEM
// certificate and key file, such as a mounted Secret. It loads them again
// when either file changes, so a renewed certificate applies without a
// restart.
type CertificateFiles struct {
	Cert, Key string

	mu      sync.Mutex
	cert    *tls.Certificate
	certMod time.Time
	keyMod  time.Time
}

// Load reads the files now. Call it at startup to fail fast.
func (c *CertificateFiles) Load() error {
	_, err := c.GetCertificate(nil)
	return err
}

// GetCertificate is a tls.Config.GetCertificate.
func (c *CertificateFiles) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	certInfo, certErr := os.Stat(c.Cert)
	keyInfo, keyErr := os.Stat(c.Key)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cert != nil && (certErr != nil || keyErr != nil || (certInfo.ModTime().Equal(c.certMod) && keyInfo.ModTime().Equal(c.keyMod))) {
		// Keep serving the loaded certificate while the files are
		// unchanged or briefly missing during a Secret update.
		return c.cert, nil
	}
	cert, err := tls.LoadX509KeyPair(c.Cert, c.Key)
	if err != nil {
		if c.cert != nil {
			return c.cert, nil
		}
		return nil, err
	}
	c.cert = &cert
	if certErr == nil && keyErr == nil {
		c.certMod, c.keyMod = certInfo.ModTime(), keyInfo.ModTime()
	}
	return c.cert, nil
}
