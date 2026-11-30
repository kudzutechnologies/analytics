// Package authority validates the signing authorities supported by Basic Station.
package authority

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/x509"
	"fmt"
	"time"
)

// Validate returns the expiration of the verified issuing path.
func Validate(trust, rest []byte, issuer *x509.Certificate, signer crypto.Signer) (time.Time, error) {
	switch signer.(type) {
	case *ecdsa.PrivateKey, *rsa.PrivateKey:
	default:
		return time.Time{}, fmt.Errorf("expected RSA or ECDSA issuer")
	}
	pub, e := x509.MarshalPKIXPublicKey(signer.Public())
	if e != nil || string(pub) != string(issuer.RawSubjectPublicKeyInfo) || !issuer.IsCA || issuer.KeyUsage&x509.KeyUsageCertSign == 0 {
		return time.Time{}, fmt.Errorf("invalid issuer signing pair")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(trust) {
		return time.Time{}, fmt.Errorf("invalid CA PEM")
	}
	inter := x509.NewCertPool()
	inter.AppendCertsFromPEM(rest)
	chains, e := issuer.Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	if e != nil {
		return time.Time{}, e
	}
	limit := issuer.NotAfter
	for _, cert := range chains[0] {
		if cert.NotAfter.Before(limit) {
			limit = cert.NotAfter
		}
	}
	return limit, nil
}
