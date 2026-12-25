// The health endpoint, served by both modes without authentication, for
// monitoring.
package main

import (
	"encoding/json"
	"net/http"
	"os"
	"time"
)

const healthPath = "/-/hub/health"

type health struct {
	Status      string `json:"status"` // "ok" | "unavailable"
	Mode        string `json:"mode"`   // "hub" | "proxy" | "mirror"
	CertExpires string `json:"certExpires,omitempty"`

	// Proxy and mirror only. Losing the upstream doesn't make them unavailable,
	// since they keep serving from cache; monitor these fields for that.
	UpstreamConnected *bool  `json:"upstreamConnected,omitempty"`
	Synced            *bool  `json:"synced,omitempty"`
	LastSync          string `json:"lastSync,omitempty"`
}

func isHealthCheck(r *http.Request) bool {
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == healthPath
}

// writeHealth reports h, with 503 when the repository root can't be read.
func writeHealth(w http.ResponseWriter, ok bool, h health) {
	h.Status = "ok"
	code := http.StatusOK
	if !ok {
		h.Status, code = "unavailable", http.StatusServiceUnavailable
	}
	h.CertExpires = rfc3339(certNotAfter.Load())
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(h)
}

func (p *proxyState) serveHealth(w http.ResponseWriter) {
	h := health{Mode: "proxy", LastSync: rfc3339(p.lastSync.Load())}
	if p.mirror {
		h.Mode = "mirror"
	}
	connected, synced := p.connected.Load(), p.synced.Load()
	h.UpstreamConnected, h.Synced = &connected, &synced
	_, err := os.Stat(p.root)
	writeHealth(w, err == nil, h)
}

func rfc3339(unix int64) string {
	if unix == 0 {
		return ""
	}
	return time.Unix(unix, 0).UTC().Format(time.RFC3339)
}
