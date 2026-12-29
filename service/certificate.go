package service

import (
	"encoding/pem"
	"net/http"
	"time"

	"github.com/tfkr-ae/marasi"
)

// certificateBody is the body of GET /certificate.
type certificateBody struct {
	PEM       string    `json:"pem"`
	Subject   string    `json:"subject"`
	Issuer    string    `json:"issuer"`
	NotBefore time.Time `json:"not_before"`
	NotAfter  time.Time `json:"not_after"`
	SPKIHash  string    `json:"spki_hash"`
}

var _ = declareTool(routeTool[noInput, certificateBody](toolSpec{
	name:   "certificate_get",
	route:  "GET /certificate",
	effect: toolReads,
	description: `Get the CA certificate Marasi signs intercepted HTTPS with, as PEM, so a client such as curl can trust the proxy. ` +
		`Write pem to a file and give it to that one client (curl --cacert); do not change the system trust store. ` +
		`Chrome started with chrome_start already trusts it. spki_hash is the base64 SHA-256 of its public key.`,
}))

func addCertificateRoutes(mux *http.ServeMux, proxy *marasi.Proxy) {
	mux.HandleFunc("GET /certificate", func(w http.ResponseWriter, r *http.Request) {
		certificate := proxy.Cert
		writeJSON(w, r, http.StatusOK, certificateBody{
			PEM:       string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Raw})),
			Subject:   certificate.Subject.String(),
			Issuer:    certificate.Issuer.String(),
			NotBefore: certificate.NotBefore,
			NotAfter:  certificate.NotAfter,
			SPKIHash:  proxy.SPKIHash,
		})
	})
}
