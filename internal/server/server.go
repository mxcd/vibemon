// Package server builds vibemon serve's HTTP side for the dashboard: the gin router with recovery,
// one wide event per request, the request metrics, the OIDC routes, the API behind authentication
// with livewire's REST routes and socket, and the dashboard itself. The harnesses' paths never reach
// it: core's admission takes those (plan D10).
package server

import (
	"errors"
	"net/http"
	"net/url"

	"github.com/gin-gonic/gin"
	"github.com/govengers/auth"
	authginadapter "github.com/govengers/auth/ginadapter"
	"github.com/govengers/livewire"
	livewireginadapter "github.com/govengers/livewire/ginadapter"
	telemetryginadapter "github.com/govengers/telemetry/ginadapter"
	wideevent "github.com/govengers/wide-event-logger"
	wideeventginadapter "github.com/govengers/wide-event-logger/ginadapter"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/mxcd/vibemon/internal/auditnote"
	"github.com/mxcd/vibemon/internal/authentication"
	"github.com/mxcd/vibemon/internal/controller"
)

// SocketPath is the route of the live socket.
const SocketPath = controller.BasePath + "/socket"

// Options configures the router; every field is required.
type Options struct {
	Engine         *livewire.Engine
	Authentication *authentication.Authentication
	Emitter        wideevent.Emitter
	Metrics        prometheus.Registerer
	Dashboard      http.Handler
	Handover       *controller.HandoverController
	// Origin is the dashboard's public origin (VIBEMON_PUBLIC_URL): a session's changes come from it.
	Origin string
}

// NewRouter builds the router.
func NewRouter(options *Options) (*gin.Engine, error) {
	if options == nil || options.Engine == nil || options.Authentication == nil || options.Emitter == nil || options.Metrics == nil || options.Dashboard == nil || options.Handover == nil || options.Origin == "" {
		return nil, errors.New("server: Options needs the Engine, the Authentication, the Emitter, the Metrics, the Dashboard, the Handover and the Origin")
	}
	wideEvents, err := wideeventginadapter.NewMiddleware(&wideeventginadapter.Options{Emitter: options.Emitter, SkipPaths: []string{SocketPath}})
	if err != nil {
		return nil, err
	}
	requestMetrics, err := telemetryginadapter.NewMetricsMiddleware(&telemetryginadapter.MetricsOptions{
		Registerer: options.Metrics, Namespace: "vibemon", SkipRoutes: []string{SocketPath},
	})
	if err != nil {
		return nil, err
	}
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	router.Use(gin.Recovery(), wideEvents, requestMetrics, securityHeaders(options.Origin), func(ginContext *gin.Context) {
		ginContext.Request = ginContext.Request.WithContext(auditnote.With(ginContext.Request.Context())) // a mutation's audit sentence
		ginContext.Next()
	})
	authginadapter.RegisterRoutes(router, options.Authentication.Routes())
	authenticated := authginadapter.Middleware(options.Authentication.Middleware)
	// Who the session is, as govengers/auth answers it: the dashboard's session module reads it.
	router.GET("/auth/me", authenticated, gin.WrapH(auth.IdentityHandler()))
	changes := sameOrigin(options.Origin)
	router.POST(controller.HandoverPath, authenticated, changes, options.Handover.Handle)
	router.POST(controller.HandoverStatusPath, authenticated, changes, options.Handover.Status)
	apiGroup := router.Group("", authenticated, changes)
	if err := livewireginadapter.RegisterRoutes(apiGroup, &livewireginadapter.Options{Engine: options.Engine}); err != nil {
		return nil, err
	}
	socket := livewireginadapter.SocketHandler(options.Engine)
	// Outside the authentication: the engine's IdentitySource names the socket, and a gone identity
	// gets 4401 instead of a refused handshake a browser cannot read (livewire D97).
	router.GET(SocketPath, func(ginContext *gin.Context) {
		ginContext.Request = ginContext.Request.WithContext(wideevent.NewContext(ginContext.Request.Context(), nil))
		socket(ginContext)
	})
	router.GET("/auth/login", func(ginContext *gin.Context) {
		target := options.Authentication.LoginURL()
		if returnTo := ginContext.Query("return_to"); returnTo != "" {
			target += "?" + url.Values{"return_to": {returnTo}}.Encode()
		}
		ginContext.Redirect(http.StatusFound, target)
	})
	router.NoRoute(func(ginContext *gin.Context) {
		path := ginContext.Request.URL.Path
		if ginContext.Request.Method != http.MethodGet && ginContext.Request.Method != http.MethodHead || hasPrefix(path, controller.BasePath) || hasPrefix(path, "/auth/") {
			status, body := livewire.ResponseFor(livewire.NotFound())
			ginContext.JSON(status, body)
			return
		}
		options.Dashboard.ServeHTTP(ginContext.Writer, ginContext.Request)
	})
	return router, nil
}

func hasPrefix(path, prefix string) bool {
	return path == prefix || len(path) > len(prefix) && path[:len(prefix)] == prefix && path[len(prefix)] == '/'
}
