package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/kelseyhightower/envconfig"
	"github.com/oklog/run"
)

// A Server is a diode Server
type Server struct {
	ctx         context.Context
	name        string
	environment string
	release     string
	logger      *slog.Logger

	mu         sync.Mutex
	components map[string]Component
	stops      []func(error)
	stopOnce   sync.Once

	componentGroup run.Group
}

// Component is used for registering components managed by the diode Server
type Component interface {
	Name() string
	Start(ctx context.Context) error
	Stop() error
}

// New returns a new Server
func New(ctx context.Context, name, release string) *Server {
	var cfg Config
	envconfig.MustProcess("", &cfg)

	logger := newLogger(cfg)

	if cfg.SentryDSN != "" {
		logger.Info("initializing sentry")
		if err := sentry.Init(sentry.ClientOptions{
			Dsn:              cfg.SentryDSN,
			Environment:      cfg.Environment,
			Debug:            cfg.SentryDebug,
			SampleRate:       cfg.SentrySampleRate,
			EnableTracing:    cfg.SentryEnableTracing,
			TracesSampleRate: cfg.SentryTracesSampleRate,
			AttachStacktrace: cfg.SentryAttachStacktrace,
			ServerName:       name,
			Release:          release,
		}); err != nil {
			logger.Error("failed to initialize sentry", "error", err)
		}
	}

	return &Server{
		ctx:            ctx,
		name:           name,
		environment:    cfg.Environment,
		release:        release,
		logger:         logger,
		components:     make(map[string]Component),
		componentGroup: run.Group{},
	}
}

// Name returns the name of the Server
func (s *Server) Name() string {
	return s.name
}

// Logger returns the logger of the Server
func (s *Server) Logger() *slog.Logger {
	return s.logger
}

// RegisterComponent registers a Component with the Server.
func (s *Server) RegisterComponent(c Component) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.components[c.Name()]; ok {
		return fmt.Errorf("Server.RegisterComponent found duplicate component registration for %s", c.Name())
	}

	s.components[c.Name()] = c

	ctx, cancel := context.WithCancel(s.ctx)

	s.stops = append(s.stops, func(err error) {
		s.logger.Debug("component interrupted", "componentName", c.Name(), "error", err)
		if err2 := c.Stop(); err2 != nil {
			s.logger.Error("failed to stop component", "componentName", c.Name(), "error", err2)
		}
		cancel()
	})
	s.componentGroup.Add(
		func() (err error) {
			componentHub := sentry.CurrentHub().Clone()
			componentHub.Scope().SetTag("component", c.Name())

			defer func() {
				if recovered := recover(); recovered != nil {
					s.reportPanic(componentHub, recovered)
					err = fmt.Errorf("component %s panicked: %v", c.Name(), recovered)
				}
			}()

			return c.Start(ctx)
		},
		s.stopComponents,
	)
	return nil
}

// stopComponents stops all components at the same time, so a shutdown takes as
// long as the slowest one needs, not as long as all of them together. The run
// group calls it once per component; the first call stops them all.
func (s *Server) stopComponents(err error) {
	s.stopOnce.Do(func() {
		var stopping sync.WaitGroup
		for _, stop := range s.stops {
			stopping.Go(func() { stop(err) })
		}
		stopping.Wait()
	})
}

// Run starts the diode Server
func (s *Server) Run() error {
	s.logger.Info("starting server", "serverName", s.name, "environment", s.environment, "release", s.release)
	s.componentGroup.Add(run.SignalHandler(s.ctx, os.Interrupt, syscall.SIGTERM))

	return s.stoppedBySignal(s.componentGroup.Run())
}

// stoppedBySignal treats a stop on a signal, such as a rollout's SIGTERM, as a
// clean exit.
func (s *Server) stoppedBySignal(err error) error {
	var sigErr run.SignalError
	if errors.As(err, &sigErr) {
		s.logger.Info("server stopped on signal", "signal", sigErr.Signal.String())
		return nil
	}
	return err
}

// Recover reports a panic in main and exits 1, so the process does not end as a clean stop.
// Defer it first in main: it runs last, and the exit skips no other deferred call.
func (s *Server) Recover(hub *sentry.Hub) {
	if recovered := recover(); recovered != nil {
		s.reportPanic(hub, recovered)
		os.Exit(1)
	}
}

func (s *Server) reportPanic(hub *sentry.Hub, recovered any) {
	args := []any{"error", recovered}
	if hub != nil && hub.Client() != nil {
		eventID := hub.Recover(recovered)
		args = append(args, "eventID", eventID)
		sentry.Flush(2 * time.Second)
	}
	s.logger.Error("recovered from panic", args...)
}

func newLogger(cfg Config) *slog.Logger {
	var l slog.Level
	switch strings.ToUpper(cfg.LoggingLevel) {
	case "DEBUG":
		l = slog.LevelDebug
	case "INFO":
		l = slog.LevelInfo
	case "WARN":
		l = slog.LevelWarn
	case "ERROR":
		l = slog.LevelError
	default:
		l = slog.LevelDebug
	}

	var h slog.Handler
	switch strings.ToUpper(cfg.LoggingFormat) {
	case "TEXT":
		h = slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: l, AddSource: false})
	case "JSON":
		h = slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: l, AddSource: false})
	default:
		h = slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: l, AddSource: false})
	}

	return slog.New(h)
}
