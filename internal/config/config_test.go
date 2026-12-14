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
