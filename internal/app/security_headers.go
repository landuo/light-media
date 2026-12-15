package app

import "net/http"

// The admin UI runs plugin-supplied Vue modules with eval support, so
// script-src keeps 'unsafe-eval'. Inline scripts, event-handler attributes and
// external script origins stay blocked, and frames cannot embed the app.
const appContentSecurityPolicy = "default-src 'self'; script-src 'self' 'unsafe-eval'; style-src 'self' 'unsafe-inline'; img-src * data: blob:; font-src 'self' data:; connect-src *; media-src * data: blob:; frame-src *; worker-src 'self' blob:; object-src 'none'; base-uri 'self'; frame-ancestors 'none'"

func setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", appContentSecurityPolicy)
}
