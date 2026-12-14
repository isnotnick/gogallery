package media

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// fakeTool creates an executable file called name in dir and returns its path.
func fakeTool(t *testing.T, dir, name string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFindToolNextToExecutable(t *testing.T) {
	exeDir := t.TempDir()
	want := fakeTool(t, exeDir, "fftool")
	t.Setenv("PATH", t.TempDir()) // not on the PATH
	got, err := findTool("fftool", exeDir)
	if err != nil || got != want {
		t.Fatalf("findTool = %q, %v; want %q", got, err, want)
	}
}

func TestFindToolInCurrentDirectory(t *testing.T) {
	dir := t.TempDir()
	want := fakeTool(t, dir, "fftool")
	t.Chdir(dir)
	// "." on the PATH reproduces Windows' implicit current-directory search,
	// which makes exec.LookPath return exec.ErrDot.
	t.Setenv("PATH", ".")
	got, err := findTool("fftool", t.TempDir())
	if err != nil {
		t.Fatalf("findTool: %v", err)
	}
	if !filepath.IsAbs(got) || filepath.Base(got) != filepath.Base(want) {
		t.Fatalf("findTool = %q; want an absolute path to %q", got, want)
	}
}

func TestFindToolRelativePath(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, filepath.Join(dir), "fftool")
	t.Chdir(filepath.Dir(dir))
	got, err := findTool(filepath.Join(filepath.Base(dir), "fftool"), "")
	if err != nil || !filepath.IsAbs(got) {
		t.Fatalf("findTool = %q, %v", got, err)
	}
}

func TestFindToolMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := findTool("definitely-not-a-real-tool", t.TempDir()); err == nil {
		t.Fatal("expected an error")
	}
}
