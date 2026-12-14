package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestExampleConfigLoads(t *testing.T) {
	cfg, err := Load("../../gogallery.example.json")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ScanInterval.Duration != 10*time.Minute || cfg.SessionTTL.Duration != 720*time.Hour || cfg.Transcode.CRF != 23 {
		t.Errorf("unexpected values: %+v", cfg)
	}
}

func TestFlagsOverrideFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "c.json")
	os.WriteFile(file, []byte(`{"media_dir": "`+filepath.ToSlash(dir)+`", "listen": ":1", "workers": 7, "scan_interval": "1h"}`), 0o600)
	cfg, err := FromArgs("test", []string{"-config", file, "-listen", ":2", "-password", "pw"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":2" || cfg.Workers != 7 || cfg.ScanInterval.Duration != time.Hour || cfg.Password != "pw" {
		t.Errorf("got %+v", cfg)
	}
	if _, err := FromArgs("test", []string{"-config", file, "-workers", "3", dir}); err != nil {
		t.Fatal(err)
	}
}

func TestUnknownKeyRejected(t *testing.T) {
	file := filepath.Join(t.TempDir(), "c.json")
	os.WriteFile(file, []byte(`{"mediadir": "x"}`), 0o600)
	if _, err := Load(file); err == nil {
		t.Error("expected an error for a misspelt key")
	}
}

func TestHTTPSValidation(t *testing.T) {
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	os.WriteFile(cert, []byte("x"), 0o600)
	os.WriteFile(key, []byte("x"), 0o600)

	cfg, err := FromArgs("test", []string{"-https", "-https-listen", "9443", "-tls-cert", cert, "-tls-key", key, dir})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.HTTPS.Enabled || cfg.HTTPS.Listen != ":9443" || cfg.Listen != ":8080" {
		t.Errorf("got %+v", cfg)
	}
	if cfg, err := FromArgs("test", []string{"-listen", "", "-https", "-tls-cert", cert, "-tls-key", key, dir}); err != nil || cfg.Listen != "" {
		t.Errorf("HTTPS only: %v %q", err, cfg.Listen)
	}

	bad := map[string][]string{
		"no key":           {"-https", "-tls-cert", cert, dir},
		"missing file":     {"-https", "-tls-cert", cert, "-tls-key", filepath.Join(dir, "nope.pem"), dir},
		"same port":        {"-https", "-https-listen", "8080", "-tls-cert", cert, "-tls-key", key, dir},
		"nothing to serve": {"-listen", "", dir},
	}
	for name, args := range bad {
		if _, err := FromArgs("test", args); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	// HTTPS settings are ignored while it is disabled.
	if _, err := FromArgs("test", []string{"-tls-cert", "/nonexistent", dir}); err != nil {
		t.Errorf("disabled HTTPS should not check files: %v", err)
	}
}
