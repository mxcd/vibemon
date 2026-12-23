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
	"github.com/govengers/auth/session"
	"github.com/govengers/auth/session/postgresbackend"
	"github.com/govengers/config/v2"
	"github.com/govengers/livewire"
	wideevent "github.com/govengers/wide-event-logger"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/expfmt"

	"github.com/mxcd/vibemon/internal/auditnote"
	"github.com/mxcd/vibemon/internal/authentication"
	"github.com/mxcd/vibemon/internal/controller"
	"github.com/mxcd/vibemon/internal/core"
	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository"
	"github.com/mxcd/vibemon/internal/server"
	"github.com/mxcd/vibemon/internal/service"
	"github.com/mxcd/vibemon/internal/sharedstate"
	"github.com/mxcd/vibemon/internal/web"
)

// configuration is serve's environment (plan, section Configuration); server.json keeps the proxy's
// bounds.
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
	// Shared mode (shared.go): the seal keys turn it on.
	SealKeys   string
	PeerListen string
	PodIP      string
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
		config.String("VIBEMON_SEAL_KEYS").Default("").Sensitive().Into(&c.SealKeys),
		config.String("VIBEMON_PEER_LISTEN").Default(":6664").Into(&c.PeerListen),
		config.String("VIBEMON_POD_IP").Default("").Into(&c.PodIP),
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

// runServe is vibemon serve: configuration, the engine (core: accounts, the proxy), and the dashboard
// and its API on the same public listener: database, repositories, services, authentication, the
// livewire engine and the router, in that order (LAY-002). It needs an IdP: its users' API keys and
// lease tokens are the only credentials the proxy admits, and keys are made in a browser session.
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
	if !configuration.dashboard() {
		return errors.New("vibemon serve needs VIBEMON_OIDC_ISSUER: the proxy admits only its users' API keys and lease tokens, " +
			"and keys are made in the dashboard (the HMAC run tokens of server.json's endpoints are gone)")
	}
	options := &core.ServeOptions{ConfigPath: *configPath, Listen: configuration.Listen, Ops: configuration.OpsListen}
	applicationOptions := &applicationOptions{Configuration: configuration}
	var store *sharedstate.Store
	if configuration.shared() {
		if store, err = openSharedStore(context.Background(), configuration); err != nil {
			return err
		}
		defer store.Close()
		// The database's clock: what has expired for one replica has expired for the next.
		options.Shared, options.Now, applicationOptions.Clock = store, store.Now, store.Now
		// Its writes of the engine's state are fenced by the store, those of the API by the database.
		applicationOptions.Epoch = store.Epoch
	}
	engine, err := core.OpenServe(options)
	if err != nil {
		return err
	}
	applicationOptions.Pool, applicationOptions.Leases = engine, engine
	if store == nil {
		applicationOptions.SQLitePath = filepath.Join(core.StateDir(), "vibemon.db")
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	cut, cutNow := context.WithCancel(context.Background())
	defer cutNow()
	app, err := newApplication(ctx, applicationOptions)
	if err != nil {
		engine.Close()
		return err
	}
	defer app.close()
	if store == nil {
		imported, err := app.database.SharedImported(ctx)
		if err == nil && imported {
			err = errors.New("this database holds the state of shared mode: set VIBEMON_SEAL_KEYS")
		}
		if err != nil {
			engine.Close()
			return err
		}
	}
	engine.MountApp(app.router)
	engine.AdmitKeys(keyAdmission(app.services))
	followAccessChanges(ctx, app, engine.ForgetUsable)
	engine.AddReadiness(app.database.Ping)
	// The writers have a context of their own: they end after the engine stopped serving, and the
	// database closes only once they stored the last samples and usage (review round 2, H).
	writers, stopWriters := context.WithCancel(context.Background())
	history := startDatabaseHistory(writers, app.database, app.repositories.history)
	leases := startLeaseKeeping(writers, app.services.leases)
	app.beforeClose = func() {
		stopWriters()
		history.Wait()
		<-leases
	}
	if err := engine.UseHistory(history); err != nil {
		engine.Close()
		return err
	}
	engine.AddMetrics(func(writer io.Writer) error { return writeMetrics(writer, app.metrics) })
	pumpPoolChanges(ctx, app.database)
	run := engine.Run
	if store != nil {
		one, err := newReplica(configuration, store, engine, app)
		if err != nil {
			engine.Close()
			return err
		}
		run = one.Run
	}
	log.Printf("vibemon serve: dashboard at %s (database: %s)", configuration.PublicURL, app.database.Dialect())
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
	return run(ctx, cut)
}

// applicationOptions is what the dashboard and its API are built from: the configuration, the pool
// they show and the lease usage its proxy holds (core's engine; stand-ins in tests) and where SQLite
// lives without DATABASE_URL.
type applicationOptions struct {
	Configuration *configuration
	Pool          service.Pool
	Leases        service.LeaseMeter
	SQLitePath    string
	// Events is where the wide events go: stderr, the journal, by default.
	Events io.Writer
	// Clock is the services' time; nil is this computer's.
	Clock service.Clock
	// Epoch fences the database's writes in shared mode (database.Fence); nil without it.
	Epoch func() int64
}

// application is the dashboard and its API: what serve mounts and the tests drive.
type application struct {
	database     *database.Database
	engine       *livewire.Engine
	router       http.Handler
	metrics      *prometheus.Registry
	services     *serviceSet
	repositories *repositorySet
	done         chan struct{}
	// beforeClose stops what still writes to the database: the history writer.
	beforeClose func()
}

func (a *application) close() {
	closing, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.engine.Close(closing); err != nil {
		log.Printf("vibemon serve: live engine close: %v", err)
	}
	<-a.done
	if a.beforeClose != nil {
		a.beforeClose()
	}
	if err := a.database.Close(); err != nil {
		log.Printf("vibemon serve: database close: %v", err)
	}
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
	db.Fence(options.Epoch)
	app, err := wireApplication(ctx, options, db, emitter, metrics)
	if err != nil {
		return nil, errors.Join(err, db.Close())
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
	sessions, err := sessionBackend(ctx, db)
	if err != nil {
		return nil, err
	}
	identities, err := authentication.New(ctx, &authentication.Options{
		Issuer: c.OIDCIssuer, ClientID: c.OIDCClientID, ClientSecret: c.OIDCClientSecret, ExternalURL: c.PublicURL,
		EncryptionKey: key, InsecureCookie: c.InsecureCookie, UserService: services.users, APIKeyService: services.keys,
		LocalLogins: repositories.localLogins, Sessions: sessions,
	})
	if err != nil {
		return nil, err
	}
	liveEngine, err := newEngine(db, repositories, services, identities, c.PublicURL)
	if err != nil {
		return nil, err
	}
	router, err := server.NewRouter(&server.Options{Engine: liveEngine, Authentication: identities, Emitter: emitter,
		Metrics: metrics, Dashboard: web.Handler(), Origin: c.PublicURL})
	if err != nil {
		return nil, err
	}
	return &application{database: db, engine: liveEngine, router: router, metrics: metrics, services: services,
		repositories: repositories, done: make(chan struct{})}, nil
}

// sessionBackend keeps the dashboard's sessions in PostgreSQL when the database is PostgreSQL, swept
// of expired rows every ten minutes; nil (in memory) on SQLite (review round 1, finding 27).
func sessionBackend(ctx context.Context, db *database.Database) (session.Backend, error) {
	pool := db.PostgresPool()
	if pool == nil {
		return nil, nil
	}
	backend, err := postgresbackend.New(&postgresbackend.Options{Pool: pool})
	if err != nil {
		return nil, err
	}
	go func() {
		sweep := time.NewTicker(10 * time.Minute)
		defer sweep.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-sweep.C:
				if _, err := backend.Sweep(ctx); err != nil {
					log.Printf("vibemon serve: expired sessions not swept: %v", err)
				}
			}
		}
	}()
	return backend, nil
}

func openDatabase(ctx context.Context, databaseURL, sqlitePath string) (*database.Database, error) {
	db, err := database.Open(ctx, &database.Options{URL: databaseURL, SQLitePath: sqlitePath})
	if err != nil {
		return nil, err
	}
	if err := db.Migrate(ctx); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return db, nil
}

type repositorySet struct {
	users       *repository.UserRepository
	localLogins *repository.LocalLoginRepository
	keys        *repository.APIKeyRepository
	accounts    *repository.AccountRepository
	audit       *repository.AuditRepository
	history     *repository.HistoryRepository
	leases      *repository.LeaseRepository
	namedPools  *repository.NamedPoolRepository
}

func newRepositories(db *database.Database) (*repositorySet, error) {
	options := &repository.Options{Database: db}
	var set repositorySet
	var failures [8]error
	set.users, failures[0] = repository.NewUserRepository(options)
	set.localLogins, failures[6] = repository.NewLocalLoginRepository(options)
	set.keys, failures[1] = repository.NewAPIKeyRepository(options)
	set.accounts, failures[2] = repository.NewAccountRepository(options)
	set.audit, failures[3] = repository.NewAuditRepository(options)
	set.history, failures[4] = repository.NewHistoryRepository(options)
	set.leases, failures[5] = repository.NewLeaseRepository(options)
	set.namedPools, failures[7] = repository.NewNamedPoolRepository(options)
	return &set, errors.Join(failures[:]...)
}

type serviceSet struct {
	users      *service.UserService
	keys       *service.APIKeyService
	pool       *service.PoolService
	namedPools *service.NamedPoolService
	audit      *service.AuditService
	leases     *service.LeaseService
}

func newServices(c *configuration, db *database.Database, repositories *repositorySet, options *applicationOptions) (*serviceSet, error) {
	var set serviceSet
	var failures [6]error
	set.users, failures[0] = service.NewUserService(&service.UserServiceOptions{UserRepository: repositories.users, LocalLoginRepository: repositories.localLogins,
		AuditRepository: repositories.audit, UnitOfWork: db, AdminEmails: c.AdminEmails, Clock: options.Clock})
	set.keys, failures[1] = service.NewAPIKeyService(&service.APIKeyServiceOptions{APIKeyRepository: repositories.keys,
		UserRepository: repositories.users, NamedPoolRepository: repositories.namedPools, Clock: options.Clock})
	set.namedPools, failures[5] = service.NewNamedPoolService(&service.NamedPoolServiceOptions{NamedPoolRepository: repositories.namedPools,
		APIKeyRepository: repositories.keys, UserRepository: repositories.users, Pool: options.Pool, Clock: options.Clock})
	if failures[5] != nil {
		return nil, failures[5]
	}
	set.pool, failures[2] = service.NewPoolService(&service.PoolServiceOptions{Pool: options.Pool, AccountRepository: repositories.accounts,
		UserRepository: repositories.users, UnitOfWork: db, NamedPoolRepository: repositories.namedPools, Clock: options.Clock})
	set.audit, failures[3] = service.NewAuditService(&service.AuditServiceOptions{AuditRepository: repositories.audit, UserRepository: repositories.users})
	set.leases, failures[4] = service.NewLeaseService(&service.LeaseServiceOptions{LeaseRepository: repositories.leases,
		UserRepository: repositories.users, Meter: options.Leases, NamedPools: set.namedPools, Clock: options.Clock})
	return &set, errors.Join(failures[:]...)
}

func newEngine(db *database.Database, repositories *repositorySet, services *serviceSet, identities *authentication.Authentication, origin string) (*livewire.Engine, error) {
	registry, err := controller.NewRegistry(&controller.RegistryOptions{UserService: services.users, APIKeyService: services.keys,
		PoolService: services.pool, NamedPoolService: services.namedPools, AuditService: services.audit, LeaseService: services.leases,
		// a socket frame's mutation gets a place for its audit sentence, as a REST request does
		StartUnit: func(ctx context.Context, _ livewire.Unit) (context.Context, func()) { return auditnote.With(ctx), nil }})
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

// keyAdmission lets users' keys with the inference scope and their lease tokens through serve's
// proxy, on the accounts their users may use (plan D9).
func keyAdmission(services *serviceSet) *core.KeyAdmission {
	return &core.KeyAdmission{
		LooksLikeKey: service.LooksLikeAPIKey,
		Resolve: func(ctx context.Context, text string) (core.KeyGrant, error) {
			access, err := services.keys.ResolveForInference(ctx, text)
			switch {
			case errors.Is(err, auth.ErrUnauthenticated):
				return core.KeyGrant{}, core.ErrKeyRefused
			case errors.Is(err, model.ErrForbidden):
				return core.KeyGrant{}, core.ErrKeyNotForInference
			}
			grant := core.KeyGrant{UserID: access.UserID, KeyID: access.KeyID, Pooled: access.Pooled}
			for _, pool := range access.Pools {
				grant.Pools = append(grant.Pools, core.PoolRef{ID: pool.ID, Name: pool.Name})
			}
			return grant, err
		},
		LooksLikeLease: service.LooksLikeLeaseToken,
		ResolveLease: func(ctx context.Context, text string) (core.LeaseGrant, error) {
			access, err := services.leases.ResolveForProxy(ctx, text)
			switch {
			case errors.Is(err, auth.ErrUnauthenticated):
				return core.LeaseGrant{}, core.ErrKeyRefused
			case errors.Is(err, service.ErrLeasePool):
				return core.LeaseGrant{}, core.ErrLeasePool
			case errors.Is(err, service.ErrLeaseLapsed):
				return core.LeaseGrant{}, core.ErrLeaseLapsed
			}
			grant := core.LeaseGrant{UserID: access.UserID, TokenID: access.TokenID, Until: access.Until}
			if access.Pool != nil {
				grant.Pool = &core.PoolRef{ID: access.Pool.ID, Name: access.Pool.Name}
			}
			return grant, err
		},
		Usable: services.pool.UsableAccounts,
		KeyPoolAccounts: func(ctx context.Context, poolID, keyID string) (map[string]bool, error) {
			accounts, err := services.namedPools.AccountsForKey(ctx, poolID, keyID)
			if errors.Is(err, service.ErrPoolClosed) {
				return nil, core.ErrPoolClosed
			}
			return accounts, err
		},
		LeasePoolAccounts: func(ctx context.Context, poolID, leaseID string) (map[string]bool, error) {
			accounts, err := services.namedPools.AccountsForLease(ctx, poolID, leaseID)
			if errors.Is(err, service.ErrLeasePool) {
				return nil, core.ErrLeasePool
			}
			return accounts, err
		},
	}
}

// The lease usage the proxy holds goes into the database at least this often; tokens and usage past
// their keep are deleted once an hour.
const (
	leaseFlushEvery = 30 * time.Second
	leaseSweepEvery = time.Hour
)

// startLeaseKeeping writes the proxy's lease usage every leaseFlushEvery and sweeps the tokens past
// their keep every leaseSweepEvery until ctx ends; the channel closes when it stopped. What the proxy
// holds at the end stays in runs.json for the next start (core takes nothing once that is written).
func startLeaseKeeping(ctx context.Context, leases *service.LeaseService) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		flush, sweep := time.NewTicker(leaseFlushEvery), time.NewTicker(leaseSweepEvery)
		defer flush.Stop()
		defer sweep.Stop()
		for {
			select {
			case <-flush.C:
				if err := leases.Flush(ctx); err != nil {
					log.Printf("vibemon serve: lease usage not written (kept for the next pass): %v", err)
				}
			case <-sweep.C:
				if _, err := leases.DeleteExpired(ctx); err != nil {
					log.Printf("vibemon serve: old lease tokens not deleted: %v", err)
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return done
}

// databaseHistory is core's history store on the database: serve's polls and a history loaded into
// usage_samples in one place, kept historyRetention (plan D13). Append only queues: one writer goroutine
// stores the samples, outside any mutation's transaction (a poll may append while a mutation holds
// SQLite's write lock, review round 1, finding 7) and outside vault.lock.
type databaseHistory struct {
	database   *database.Database
	repository *repository.HistoryRepository
	queue      chan []model.UsageSample
	done       chan struct{}
}

// historyRetention is how long samples stay: twice the rundown's longest range.
const historyRetention = 28 * 24 * time.Hour

// historyQueue is how many appends wait for the writer: a poll appends once per tick.
const historyQueue = 256

// startDatabaseHistory starts the writer; it stores what was queued and stops when ctx ends.
func startDatabaseHistory(ctx context.Context, db *database.Database, history *repository.HistoryRepository) *databaseHistory {
	h := &databaseHistory{database: db, repository: history, queue: make(chan []model.UsageSample, historyQueue), done: make(chan struct{})}
	go h.write(ctx)
	return h
}

func (h *databaseHistory) Append(samples []model.UsageSample) error {
	select {
	case h.queue <- samples:
		return nil
	default:
		return errors.New("the history writer is behind: samples dropped")
	}
}

func (h *databaseHistory) Store(samples []model.UsageSample) error {
	_, err := h.repository.Append(context.Background(), samples)
	return err
}

// Wait returns once the writer stored what was queued and stopped (its context ended).
func (h *databaseHistory) Wait() { <-h.done }

// Since reads on a connection beside the caller's transaction (Database.Aside): a rundown read
// holds its transaction's connection while the charts, under one process-wide lock, read the
// history; from the main pool that read would wait for a connection those reads hold (review
// round 5, finding 1).
func (h *databaseHistory) Since(ctx context.Context, since time.Time) ([]model.UsageSample, error) {
	var samples []model.UsageSample
	err := h.database.Aside(ctx, func(ctx context.Context) error {
		var err error
		samples, err = h.repository.Since(ctx, since)
		return err
	})
	return samples, err
}

// write stores every queued append and sweeps the old samples once an hour.
func (h *databaseHistory) write(ctx context.Context) {
	defer close(h.done)
	sweep := time.NewTicker(time.Hour)
	defer sweep.Stop()
	store := func(samples []model.UsageSample) {
		if _, err := h.repository.Append(context.WithoutCancel(ctx), samples); err != nil {
			log.Printf("vibemon serve: %d usage samples not stored: %v", len(samples), err)
		}
	}
	for {
		select {
		case samples := <-h.queue:
			store(samples)
		case <-sweep.C:
			if _, err := h.repository.DeleteBefore(ctx, time.Now().Add(-historyRetention)); err != nil {
				log.Printf("vibemon serve: old usage samples not deleted: %v", err)
			}
		case <-ctx.Done():
			for {
				select {
				case samples := <-h.queue:
					store(samples)
				default:
					return
				}
			}
		}
	}
}

// followAccessChanges acts on a committed change of who may do what (review round 1, finding 20): the
// proxy asks again which accounts a key's user may use, and every socket re-validates its identity,
// so an unshare, a demotion or a deactivation reaches inference and open pages at once. A change of the
// named pools reaches the pages alone: admission reads them on every request.
func followAccessChanges(ctx context.Context, app *application, forgetUsable func()) {
	changed := make(chan struct{}, 1)
	go func() {
		_ = app.database.Feed().Run(ctx, func(change livewire.Change) {
			switch change.Table {
			case repository.TableUsers, repository.TableAccountOwners, repository.TableAccountShares, repository.TableAPIKeys:
				forgetUsable()
			case repository.TableNamedPools, repository.TablePoolAccounts, repository.TableAPIKeyPools:
			default:
				return
			}
			select {
			case changed <- struct{}{}:
			default:
			}
		}, func() {})
	}()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-changed:
				app.engine.RevalidateAll()
			}
		}
	}()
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
