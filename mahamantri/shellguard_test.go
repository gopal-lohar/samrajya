package main

import (
	"context"
	"encoding/json"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/gopal-lohar/samrajya/mahamantri/bridge"
)

// Every session, the main included, has its shells guarded.
func TestSessionsStartWithTheShellGuard(t *testing.T) {
	for _, role := range []string{bridge.RoleMain, bridge.RoleWorker} {
		var argv []string
		l := &claudeLauncher{command: "claude", stateDir: t.TempDir(), shellGuard: "/rel/scripts/worker-shell.sh", service: "samrajya-test",
			run: func(_ context.Context, a []string, _ string) ([]byte, error) {
				argv = a
				return []byte("backgrounded · 1a2b3c4d · x\n"), nil
			}}
		if _, err := l.Launch(context.Background(), bridge.Agent{ID: "x", Role: role, Name: "samrajya-x-g1", Secret: "s"}, "hi"); err != nil {
			t.Fatal(err)
		}
		var settings struct{ Env map[string]string }
		json.Unmarshal([]byte(argv[slices.Index(argv, "--settings")+1]), &settings)
		if settings.Env["BASH_ENV"] != "/rel/scripts/worker-shell.sh" || settings.Env["SAMRAJYA_SERVICE"] != "samrajya-test" {
			t.Errorf("%s: env %v", role, settings.Env)
		}
	}
}

// What the guard refuses and lets through, in real shells against
// processes the script starts itself.
func TestTheShellGuard(t *testing.T) {
	for _, tool := range []string{"bash", "pgrep", "setsid"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s here", tool)
		}
	}
	out, err := exec.Command("bash", "../scripts/worker-shell_test.sh").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "all passed") {
		t.Errorf("%v\n%s", err, out)
	}
}
