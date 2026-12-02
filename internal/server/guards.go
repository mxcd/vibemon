package server

import (
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/govengers/auth"

	"github.com/mxcd/vibemon/internal/actor"
)

// sameOrigin refuses a change a browser's session cookie authenticated unless it comes from the
// dashboard's own origin and carries JSON (review round 1, finding 4): SameSite=Lax keeps other
// sites out, not sibling origins under the same site, and a text/plain POST needs no preflight. A
// request with an API key carries no ambient credential and passes; so do reads.
func sameOrigin(origin string) gin.HandlerFunc {
	return func(ginContext *gin.Context) {
		request := ginContext.Request
		switch request.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			ginContext.Next()
			return
		}
		if identity := auth.IdentityFrom(request.Context()); identity == nil || identity.Provider == actor.APIKeyProvider {
			ginContext.Next()
			return
		}
		sent := request.Header.Get("Origin")
		sameSite := sent == origin || sent == "" && request.Header.Get("Sec-Fetch-Site") == "same-origin"
		if !sameSite {
			auth.WriteError(ginContext.Writer, &auth.Error{Kind: auth.ErrForbidden, Code: "forbidden", Reason: "cross-origin change"})
			ginContext.Abort()
			return
		}
		if request.ContentLength != 0 {
			mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
			if err != nil || mediaType != "application/json" {
				ginContext.AbortWithStatusJSON(http.StatusUnsupportedMediaType, gin.H{"code": "unsupported_media_type", "message": "send JSON"})
				return
			}
		}
		ginContext.Next()
	}
}

// securityHeaders are on every answer of the dashboard and its API (review round 1, finding 17): the
// page loads only its own scripts and connects only to its own origin (and socket), may not be
// framed, sends no referrer elsewhere, and on https the browser keeps to https.
func securityHeaders(origin string) gin.HandlerFunc {
	socket := ""
	if parsed, err := url.Parse(origin); err == nil {
		scheme := "ws"
		if parsed.Scheme == "https" {
			scheme = "wss"
		}
		socket = " " + scheme + "://" + parsed.Host
	}
	policy := strings.Join([]string{
		"default-src 'self'", "script-src 'self'", "style-src 'self' 'unsafe-inline'", "img-src 'self' data:",
		"font-src 'self'", "connect-src 'self'" + socket, "frame-ancestors 'none'", "base-uri 'none'",
		"form-action 'self'", "object-src 'none'",
	}, "; ")
	https := strings.HasPrefix(origin, "https://")
	return func(ginContext *gin.Context) {
		header := ginContext.Writer.Header()
		header.Set("Content-Security-Policy", policy)
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Referrer-Policy", "same-origin")
		header.Set("X-Frame-Options", "DENY")
		if https {
			header.Set("Strict-Transport-Security", "max-age=31536000")
		}
		ginContext.Next()
	}
}
