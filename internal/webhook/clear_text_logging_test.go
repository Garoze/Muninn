package webhook

import (
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/garoze/muninn/internal/config"
)

// TestSecretProviderClassMismatch_LogsNoSecretKeyOrValue checks that the
// mismatch error the webhook logs carries neither the secret key names nor the
// secret value.
func TestSecretProviderClassMismatch_LogsNoSecretKeyOrValue(t *testing.T) {
	// A secret value never reaches this process, so it must never appear here.
	const secretValue = "VAULT-VALUE-must-never-be-logged-9f3a1c"
	// Key-name sentinels, chosen not to be substrings of the object name.
	const wantKey = "KEYNAME-want-7a1c"
	const gotKey = "KEYNAME-got-9b2d"
	const objectName = "api_creds"

	cfg := testSPCConfig(config.SecretSPCModeReference)
	want := []SecretRef{{
		Key: objectName + "_ref", ObjectName: objectName,
		Provider: "vault", Path: "secret/data/prod/api", SecretKey: wantKey,
	}}
	existing := buildSecretProviderClassSpec(cfg, []SecretRef{{
		Key: objectName + "_ref", ObjectName: objectName,
		Provider: "vault", Path: "secret/data/prod/api", SecretKey: gotKey,
	}})

	err := validateReferencedSpec(spcName("prod"), existing, want)
	if err == nil {
		t.Fatal("expected a secretKey mismatch error")
	}

	core, logs := observer.New(zap.ErrorLevel)
	zap.New(core).Error("failed to reconcile SecretProviderClass, denying admission",
		zap.String("namespace", "prod"),
		zap.Error(err),
	)
	entry := logs.All()[0]
	buf, encErr := zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()).
		EncodeEntry(entry.Entry, entry.Context)
	if encErr != nil {
		t.Fatalf("encode log entry: %v", encErr)
	}
	logged := buf.String()
	t.Logf("logged line:\n  %s", strings.TrimSpace(logged))

	if !strings.Contains(logged, objectName) {
		t.Errorf("object name %q should stay in the log: %s", objectName, logged)
	}
	for _, k := range []string{wantKey, gotKey} {
		if strings.Contains(logged, k) {
			t.Errorf("secret key name %q reached the log: %s", k, logged)
		}
	}
	if strings.Contains(logged, secretValue) {
		t.Fatalf("a secret value reached the log: %s", logged)
	}
}
