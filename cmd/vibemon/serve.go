package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/govengers/auth"
	"github.com/govengers/auth/password"
	"github.com/govengers/auth/session"
	"github.com/govengers/config/v2"
	"github.com/govengers/livewire"
	wideevent "github.com/govengers/wide-event-logger"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/expfmt"

	"github.com/mxcd/vibemon/internal/authentication"
	"github.com/mxcd/vibemon/internal/controller"
	"github.com/mxcd/vibemon/internal/core"
	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository"
	"github.com/mxcd/vibemon/internal/server"
	"github.com/mxcd/vibemon/internal/service"
	"github.com/mxcd/vibemon/internal/web"
)

// configuration is serve's environment (plan, section Configuration); server.json keeps the run
// token endpoints as before.
type configuration struct {
	DatabaseURL      string
	PublicURL        string
	OIDCIssuer       string
	OIDCClientID     string
	OIDCClientSecret string
	SessionKey       string
	AdminEmails      []string
	InsecureCookie   bool
	Listen           string
	OpsListen        string
}

// dashboard reports whether the dashboard and its API run: only with an IdP to sign in at.
func (c *configuration) dashboard() bool { return c.OIDCIssuer != "" }

func loadConfiguration() (*configuration, error) {
	c := &configuration{}
	err := config.LoadConfigWithOptions([]config.Value{
		config.String("DATABASE_URL").Default("").Sensitive().Into(&c.DatabaseURL),
		config.String("VIBEMON_PUBLIC_URL").Default("http://127.0.0.1:6661").Into(&c.PublicURL),
		config.String("VIBEMON_OIDC_ISSUER").Default("").Into(&c.OIDCIssuer),
		config.String("VIBEMON_OIDC_CLIENT_ID").Default("").Into(&c.OIDCClientID),
		config.String("VIBEMON_OIDC_CLIENT_SECRET").Default("").Sensitive().Into(&c.OIDCClientSecret),
		config.String("VIBEMON_SESSION_KEY").Default("").Sensitive().Into(&c.SessionKey),
		config.StringArray("VIBEMON_ADMIN_EMAILS").Default([]string{}).Into(&c.AdminEmails),
		config.Bool("VIBEMON_INSECURE_COOKIE").Default(false).Into(&c.InsecureCookie),
		config.String("VIBEMON_LISTEN").Default("").Into(&c.Listen),
		config.String("VIBEMON_OPS_LISTEN").Default("").Into(&c.OpsListen),
	}, &config.LoadConfigOptions{DisableDotEnv: true}) // a CLI runs anywhere: never a stranger's .env
	if err != nil {
		return nil, err
	}
	public, err := url.Parse(c.PublicURL)
	if err != nil || (public.Scheme != "http" && public.Scheme != "https") || public.Host == "" || public.Path != "" && public.Path != "/" {
		return nil, errors.New("VIBEMON_PUBLIC_URL: an http or https origin without a path, for example https://vibemon.example.com")
	}
	c.PublicURL = public.Scheme + "://" + public.Host
	if c.dashboard() && (c.OIDCClientID == "" || c.OIDCClientSecret == "" || c.SessionKey == "") {
		return nil, errors.New("VIBEMON_OIDC_ISSUER needs VIBEMON_OIDC_CLIENT_ID, VIBEMON_OIDC_CLIENT_SECRET and VIBEMON_SESSION_KEY")
	}
	return c, nil
}

// runServe is vibemon serve: configuration, the engine (core: run tokens, accounts, the proxy), and
// with an IdP the dashboard and its API on the same public listener: database, repositories,
// services, authentication, the livewire engine and the router, in that order (LAY-002).
func runServe(args []string) error {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	configPath := flags.String("config", "", "server configuration (default: VIBEMON_CONFIG, else $VIBEMON_STATE/server.json)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return errors.New("usage: vibemon serve [--config <file>]")
	}
	configuration, err := loadConfiguration()
	if err != nil {
		return err
	}
	config.Print()
	engine, err := core.OpenServe(&core.ServeOptions{ConfigPath: *configPath, WithKeys: configuration.dashboard(),
		Listen: configuration.Listen, Ops: configuration.OpsListen})
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	cut, cutNow := context.WithCancel(context.Background())
	defer cutNow()
	if configuration.dashboard() {
		app, err := newApplication(ctx, &applicationOptions{Configuration: configuration, Pool: engine,
			SQLitePath: filepath.Join(core.StateDir(), "vibemon.db")})
		if err != nil {
			engine.Close()
			return err
		}
		defer app.close()
		engine.MountApp(app.router)
		engine.AdmitKeys(keyAdmission(app.services))
		engine.AddReadiness(app.database.Ping)
		engine.AddMetrics(func(writer io.Writer) error { return writeMetrics(writer, app.metrics) })
		pumpPoolChanges(ctx, app.database)
		log.Printf("vibemon serve: dashboard at %s (database: %s)", configuration.PublicURL, app.database.Dialect())
	}
	// The first signal drains, a second cuts the drain short; both end in the same exit order, so a
	// refresh in flight still stores its token.
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGTERM, os.Interrupt)
	go func() {
		<-signals
		stop()
		<-signals
		log.Printf("vibemon serve: second signal, cutting the drain")
		cutNow()
	}()
	return engine.Run(ctx, cut)
}

// applicationOptions is what the dashboard and its API are built from: the configuration, the pool
// they show (core's engine; a stand-in in tests), where SQLite lives without DATABASE_URL, and the
// API keys' hash cost (nil: argon2id's defaults).
type applicationOptions struct {
	Configuration  *configuration
	Pool           service.Pool
	SQLitePath     string
	HashParameters *password.Parameters
	// Events is where the wide events go: stderr, the journal, by default.
	Events io.Writer
}

// application is the dashboard and its API: what serve mounts and the tests drive.
type application struct {
	database *database.Database
	engine   *livewire.Engine
	router   http.Handler
	metrics  *prometheus.Registry
	services *serviceSet
	done     chan struct{}
}

func (a *application) close() {
	closing, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a.engine.Close(closing)
	<-a.done
	a.database.Close()
}

// newApplication wires the database, the repositories, the services, the authentication, the live
// engine and the router, in this order (LAY-002), and starts the engine on ctx.
func newApplication(ctx context.Context, options *applicationOptions) (*application, error) {
	c := options.Configuration
	events := options.Events
	if events == nil {
		events = os.Stderr
	}
	emitter := wideevent.NewJSONEmitter(&wideevent.JSONEmitterOptions{Writer: events})
	metrics := prometheus.NewRegistry()
	db, err := openDatabase(ctx, c.DatabaseURL, options.SQLitePath)
	if err != nil {
		return nil, err
	}
	app, err := wireApplication(ctx, options, db, emitter, metrics)
	if err != nil {
		db.Close()
		return nil, err
	}
	go func() {
		defer close(app.done)
		if err := app.engine.Run(ctx); err != nil {
			log.Printf("vibemon serve: live engine: %v", err)
		}
	}()
	return app, nil
}

func wireApplication(ctx context.Context, options *applicationOptions, db *database.Database, emitter wideevent.Emitter, metrics *prometheus.Registry) (*application, error) {
	c := options.Configuration
	repositories, err := newRepositories(db)
	if err != nil {
		return nil, err
	}
	services, err := newServices(c, db, repositories, options)
	if err != nil {
		return nil, err
	}
	key, err := session.ParseKey(c.SessionKey)
	if err != nil {
		return nil, fmt.Errorf("VIBEMON_SESSION_KEY: %w", err)
	}
	identities, err := authentication.New(ctx, &authentication.Options{
		Issuer: c.OIDCIssuer, ClientID: c.OIDCClientID, ClientSecret: c.OIDCClientSecret, ExternalURL: c.PublicURL,
		EncryptionKey: key, InsecureCookie: c.InsecureCookie, UserService: services.users, APIKeyService: services.keys,
	})
	if err != nil {
		return nil, err
	}
	liveEngine, err := newEngine(db, repositories, services, identities, c.PublicURL)
	if err != nil {
		return nil, err
	}
	router, err := server.NewRouter(&server.Options{Engine: liveEngine, Authentication: identities, Emitter: emitter,
		Metrics: metrics, Dashboard: web.Handler()})
	if err != nil {
		return nil, err
	}
	return &application{database: db, engine: liveEngine, router: router, metrics: metrics, services: services, done: make(chan struct{})}, nil
}

func openDatabase(ctx context.Context, databaseURL, sqlitePath string) (*database.Database, error) {
	db, err := database.Open(ctx, &database.Options{URL: databaseURL, SQLitePath: sqlitePath})
	if err != nil {
		return nil, err
	}
	if err := db.Migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

type repositorySet struct {
	users    *repository.UserRepository
	keys     *repository.APIKeyRepository
	accounts *repository.AccountRepository
	audit    *repository.AuditRepository
}

func newRepositories(db *database.Database) (*repositorySet, error) {
	options := &repository.Options{Database: db}
	var set repositorySet
	var failures [4]error
	set.users, failures[0] = repository.NewUserRepository(options)
	set.keys, failures[1] = repository.NewAPIKeyRepository(options)
	set.accounts, failures[2] = repository.NewAccountRepository(options)
	set.audit, failures[3] = repository.NewAuditRepository(options)
	return &set, errors.Join(failures[:]...)
}

type serviceSet struct {
	users *service.UserService
	keys  *service.APIKeyService
	pool  *service.PoolService
	audit *service.AuditService
}

func newServices(c *configuration, db *database.Database, repositories *repositorySet, options *applicationOptions) (*serviceSet, error) {
	var set serviceSet
	var failures [4]error
	set.users, failures[0] = service.NewUserService(&service.UserServiceOptions{UserRepository: repositories.users,
		AuditRepository: repositories.audit, UnitOfWork: db, AdminEmails: c.AdminEmails})
	set.keys, failures[1] = service.NewAPIKeyService(&service.APIKeyServiceOptions{APIKeyRepository: repositories.keys,
		UserRepository: repositories.users, HashParameters: options.HashParameters})
	set.pool, failures[2] = service.NewPoolService(&service.PoolServiceOptions{Pool: options.Pool, AccountRepository: repositories.accounts,
		UserRepository: repositories.users})
	set.audit, failures[3] = service.NewAuditService(&service.AuditServiceOptions{AuditRepository: repositories.audit})
	return &set, errors.Join(failures[:]...)
}

func newEngine(db *database.Database, repositories *repositorySet, services *serviceSet, identities *authentication.Authentication, origin string) (*livewire.Engine, error) {
	registry, err := controller.NewRegistry(&controller.RegistryOptions{UserService: services.users, APIKeyService: services.keys,
		PoolService: services.pool, AuditService: services.audit})
	if err != nil {
		return nil, err
	}
	audit, err := repository.NewLivewireAuditStore(repositories.audit)
	if err != nil {
		return nil, err
	}
	return livewire.NewEngine(&livewire.EngineOptions{Registry: registry, ChangeFeed: db.Feed(), IdentitySource: identities,
		Transactor: db, AuditStore: audit, AllowedOrigins: []string{origin}})
}

// keyAdmission lets users' keys with the inference scope through serve's proxy, on the accounts
// their users may use (plan D9).
func keyAdmission(services *serviceSet) *core.KeyAdmission {
	return &core.KeyAdmission{
		LooksLikeKey: service.LooksLikeAPIKey,
		Resolve: func(ctx context.Context, text string) (string, string, error) {
			userID, keyID, err := services.keys.ResolveForInference(ctx, text)
			switch {
			case errors.Is(err, auth.ErrUnauthenticated):
				return "", "", core.ErrKeyRefused
			case errors.Is(err, model.ErrForbidden):
				return "", "", core.ErrKeyNotForInference
			}
			return userID, keyID, err
		},
		Usable: services.pool.UsableAccounts,
	}
}

// pumpPoolChanges publishes the virtual table pool when the engine's state changed, at most twice a
// second: a poll's result, a run starting or ending a request (plan D4).
func pumpPoolChanges(ctx context.Context, db *database.Database) {
	wake := make(chan struct{}, 1)
	core.OnChange(func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	})
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-wake:
			}
			db.Feed().Publish(controller.TablePool)
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
	}()
}

// writeMetrics renders the app's registry in the text format, after serve's own metrics.
func writeMetrics(writer io.Writer, registry *prometheus.Registry) error {
	families, err := registry.Gather()
	if err != nil {
		return err
	}
	encoder := expfmt.NewEncoder(writer, expfmt.NewFormat(expfmt.TypeTextPlain))
	for _, family := range families {
		if err := encoder.Encode(family); err != nil {
			return err
		}
	}
	return nil
}
