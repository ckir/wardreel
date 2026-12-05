package manager

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/ckir/wardreel/internal/logging"
	"github.com/ckir/wardreel/internal/store"
)

// TestManagerUsesProvidedSecrets checks the serve wiring: main owns the
// registry and the redacting root logger; the manager fills the registry,
// does not wrap again and tags its lines component=manager.
func TestManagerUsesProvidedSecrets(t *testing.T) {
	st, _, _ := openTestEnv(t, true)
	if err := st.CreateCamera(store.Camera{
		ID: "cam1", Name: "Cam", Enabled: false, RecordMode: "continuous",
		FallbackMode: "continuous", MotionMode: "full",
	}, []store.Stream{{Role: "main", RTSPURL: "rtsp://127.0.0.1:1/main", Username: "u", Password: "MainSecretPass123", Transport: "tcp"}}); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	reg := &store.SecretRegistry{}
	var out bytes.Buffer
	lg, err := logging.New(logging.Config{Format: logging.FormatJSON, Level: slog.LevelDebug, Stderr: &out,
		Redact: func(h slog.Handler) slog.Handler { return store.NewRedactHandler(h, reg) }})
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(Options{Store: st, DataDir: t.TempDir(), Log: lg.Logger, Secrets: reg})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if mgr.secrets != reg {
		t.Fatal("manager did not adopt the provided registry")
	}
	mgr.log.Info("probe MainSecretPass123")
	_ = lg.Close(context.Background())

	got := out.String()
	if strings.Contains(got, "MainSecretPass123") || !strings.Contains(got, "probe ***") {
		t.Fatalf("not redacted: %s", got)
	}
	if strings.Count(got, `"component":"manager"`) != 1 {
		t.Fatalf("component tag: %s", got)
	}
}
