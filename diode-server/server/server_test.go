package server_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netboxlabs/diode/diode-server/server"
	"github.com/netboxlabs/diode/diode-server/version"
)

const panicInMainEnv = "DIODE_SERVER_TEST_PANIC_IN_MAIN"

// TestMain lets a test start this binary again as a service whose main panics, so the test reads a real exit code.
func TestMain(m *testing.M) {
	if os.Getenv(panicInMainEnv) == "1" {
		panicInMain()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// panicInMain does what each service's main does: it defers Recover first, and then it panics.
func panicInMain() {
	s := server.New(context.Background(), "diode-test-server", version.Release())
	defer s.Recover(nil)

	panic("the config is broken")
}

func TestRecoverExitsNonZeroAfterAPanicInMain(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), os.Args[0])
	cmd.Env = []string{panicInMainEnv + "=1"}

	output, err := cmd.CombinedOutput()

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, string(output))
	require.Equal(t, 1, exitErr.ExitCode(), string(output))
	require.Contains(t, string(output), "the config is broken")
}

func TestNewServer(t *testing.T) {
	tests := []struct {
		desc          string
		serverName    string
		loggingLevel  string
		loggingFormat string
		sentryDSN     string
	}{
		{
			desc:          "diode-test-server with debug level and json format",
			serverName:    "diode-test-server",
			loggingLevel:  "debug",
			loggingFormat: "json",
			sentryDSN:     "",
		},
		{
			desc:          "diode-test-server2 with debug level and text format",
			serverName:    "diode-test-server2",
			loggingLevel:  "debug",
			loggingFormat: "text",
			sentryDSN:     "",
		},
		{
			desc:          "diode-test-server with info level and json format",
			serverName:    "diode-test-server",
			loggingLevel:  "info",
			loggingFormat: "json",
			sentryDSN:     "",
		},
		{
			desc:          "diode-test-server with info level and text format",
			serverName:    "diode-test-server",
			loggingLevel:  "warn",
			loggingFormat: "json",
			sentryDSN:     "",
		},
		{
			desc:          "diode-test-server with error level and text format",
			serverName:    "diode-test-server",
			loggingLevel:  "error",
			loggingFormat: "text",
			sentryDSN:     "",
		},
		{
			desc:          "diode-test-server with error level and empty format",
			serverName:    "diode-test-server",
			loggingLevel:  "error",
			loggingFormat: "",
			sentryDSN:     "",
		},
		{
			desc:          "diode-test-server with empty level and text format",
			serverName:    "diode-test-server",
			loggingLevel:  "",
			loggingFormat: "text",
			sentryDSN:     "",
		},
		{
			desc:          "diode-test-server with sentry DSN",
			serverName:    "diode-test-server",
			loggingLevel:  "error",
			loggingFormat: "text",
			sentryDSN:     "https://public@sentry.example.com/1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			ctx := context.Background()
			err := os.Setenv("LOGGING_LEVEL", tt.loggingLevel)
			require.NoError(t, err)
			err = os.Setenv("LOGGING_FORMAT", tt.loggingFormat)
			require.NoError(t, err)
			err = os.Setenv("SENTRY_DSN", tt.sentryDSN)
			require.NoError(t, err)

			s := server.New(ctx, tt.serverName, version.Release())

			assert.Equal(t, tt.serverName, s.Name())
			require.NotNil(t, s.Logger())

			handlerOK := false
			if tt.loggingFormat == "text" {
				_, handlerOK = s.Logger().Handler().(*slog.TextHandler)
			} else {
				_, handlerOK = s.Logger().Handler().(*slog.JSONHandler)
			}
			assert.True(t, handlerOK)
		})
	}
}

func TestRegisterComponent(t *testing.T) {
	tests := []struct {
		desc             string
		registrationsNum int
		err              error
	}{
		{
			desc:             "registering a component",
			registrationsNum: 1,
			err:              nil,
		},
		{
			desc:             "registering a component twice",
			registrationsNum: 2,
			err:              fmt.Errorf("Server.RegisterComponent found duplicate component registration for noop"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			ctx := context.Background()
			s := server.New(ctx, "diode-test-server", version.Release())

			var err error
			for i := 0; i < tt.registrationsNum; i++ {
				err = s.RegisterComponent(&NoopComponent{})
			}
			if tt.err != nil {
				require.EqualError(t, err, tt.err.Error())
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestRun(t *testing.T) {
	tests := []struct {
		desc      string
		component server.Component
		err       error
	}{
		{
			desc:      "running a server with the NoopComponent",
			component: &NoopComponent{},
			err:       nil,
		},
		{
			desc:      "running a server with the FailingComponent",
			component: &FailingComponent{},
			err:       fmt.Errorf("start failed"),
		},
		{
			desc:      "running a server with the PanickingComponent",
			component: &PanickingComponent{},
			err:       fmt.Errorf("component panicking panicked: start panicked"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			ctx := context.Background()
			s := server.New(ctx, "diode-test-server", version.Release())

			require.NoError(t, s.RegisterComponent(tt.component))
			err := s.Run()

			if tt.err != nil {
				require.EqualError(t, err, tt.err.Error())
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// Kubernetes stops a pod with SIGTERM. The server must stop its components
// on it, so they finish their work before the pod is killed.
func TestRunStopsOnSIGTERM(t *testing.T) {
	// Keep SIGTERM from killing the test binary if it arrives before Run
	// listens for it.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM)
	defer signal.Stop(sigs)

	s := server.New(context.Background(), "diode-test-server", version.Release())
	require.NoError(t, s.RegisterComponent(&BlockingComponent{stop: make(chan struct{})}))

	ran := make(chan error, 1)
	go func() { ran <- s.Run() }()

	deadline := time.After(2 * time.Second)
	for {
		require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
		select {
		case err := <-ran:
			require.NoError(t, err)
			return
		case <-deadline:
			t.Fatal("server did not stop on SIGTERM")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Each component may need most of the pod's termination grace period to finish
// its work, so the server must not wait for one before it stops the next.
func TestRunStopsComponentsAtTheSameTime(t *testing.T) {
	s := server.New(context.Background(), "diode-test-server", version.Release())
	var stopping sync.WaitGroup
	stopping.Add(2)
	for _, name := range []string{"first", "second"} {
		require.NoError(t, s.RegisterComponent(&MeetingComponent{name: name, stopping: &stopping, stop: make(chan struct{})}))
	}
	// Its Start returns right away, which makes the server stop the others.
	require.NoError(t, s.RegisterComponent(&NoopComponent{}))

	ran := make(chan error, 1)
	go func() { ran <- s.Run() }()

	select {
	case err := <-ran:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("components were stopped one after another")
	}
}

// MeetingComponent runs until Stop is called. Its Stop returns only once every
// component that shares stopping is being stopped.
type MeetingComponent struct {
	name     string
	stopping *sync.WaitGroup
	stop     chan struct{}
}

func (c *MeetingComponent) Name() string { return c.name }

func (c *MeetingComponent) Start(_ context.Context) error {
	<-c.stop
	return nil
}

func (c *MeetingComponent) Stop() error {
	c.stopping.Done()
	c.stopping.Wait()
	close(c.stop)
	return nil
}

// BlockingComponent runs until Stop is called.
type BlockingComponent struct{ stop chan struct{} }

func (c *BlockingComponent) Name() string { return "blocking" }

func (c *BlockingComponent) Start(_ context.Context) error {
	<-c.stop
	return nil
}

func (c *BlockingComponent) Stop() error {
	close(c.stop)
	return nil
}

type NoopComponent struct{}

func (c *NoopComponent) Name() string {
	return "noop"
}

func (c *NoopComponent) Start(_ context.Context) error {
	return nil
}

func (c *NoopComponent) Stop() error {
	return nil
}

type (
	FailingComponent   struct{}
	PanickingComponent struct{}
)

func (c *FailingComponent) Name() string {
	return "failing"
}

func (c *FailingComponent) Start(_ context.Context) error {
	return errors.New("start failed")
}

func (c *FailingComponent) Stop() error {
	return errors.New("stop failed")
}

func (c *PanickingComponent) Name() string {
	return "panicking"
}

func (c *PanickingComponent) Start(_ context.Context) error {
	panic("start panicked")
}

func (c *PanickingComponent) Stop() error {
	return nil
}
