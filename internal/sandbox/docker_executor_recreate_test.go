package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestDockerExecutorRecreatesDeadContainer stubs the `docker` CLI on PATH:
// the first `docker exec` fails with "No such container" (e.g. daemon
// restart / OOM / external prune), and after `docker rm -f` + `docker create`
// + `docker start` the retry succeeds. Without self-healing the session
// would stay wedged on the dead container ID until idle eviction.
func TestDockerExecutorRecreatesDeadContainer(t *testing.T) {
	binDir := t.TempDir()
	stateFile := filepath.Join(binDir, "state")
	t.Setenv("FAKE_DOCKER_STATE", stateFile)

	if runtime.GOOS == "windows" {
		bat := `@echo off
if "%1"=="create" (
  echo fake-cid
  exit /b 0
)
if "%1"=="start" (
  echo fake-cid
  exit /b 0
)
if "%1"=="rm" (
  echo removed>"%FAKE_DOCKER_STATE%"
  exit /b 0
)
if "%1"=="exec" (
  if exist "%FAKE_DOCKER_STATE%" (
    echo recreated-ok
    exit /b 0
  )
  echo Error response from daemon: No such container: fake-cid 1>&2
  exit /b 1
)
exit /b 0
`
		if err := os.WriteFile(filepath.Join(binDir, "docker.bat"), []byte(bat), 0o755); err != nil {
			t.Fatal(err)
		}
	} else {
		sh := `#!/bin/sh
case "$1" in
  create) echo fake-cid ;;
  start) echo fake-cid ;;
  rm) echo removed > "$FAKE_DOCKER_STATE"; exit 0 ;;
  exec)
    if [ -f "$FAKE_DOCKER_STATE" ]; then
      echo recreated-ok
    else
      echo "Error response from daemon: No such container: fake-cid" >&2
      exit 1
    fi ;;
esac
`
		if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(sh), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ex, err := NewDockerExecutor("fake-image", t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewDockerExecutor: %v", err)
	}
	defer ex.Close()

	out, err := ex.Exec(context.Background(), "echo hello", 5*time.Second)
	if err != nil {
		t.Fatalf("Exec did not self-heal after dead container: %v (out=%s)", err, out)
	}
	if strings.TrimSpace(out) != "recreated-ok" {
		t.Fatalf("unexpected exec output after recreate: %q", out)
	}
}
