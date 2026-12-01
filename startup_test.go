package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestStartupScript(t *testing.T) {
	root := t.TempDir()
	fixture := filepath.Join(root, "fixture")
	bin := filepath.Join(root, "bin")
	scratch := filepath.Join(root, "scratch")
	for _, dir := range []string{fixture, bin, scratch} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}

	// No config.sh: JIT configuration must be passed directly to run.sh.
	runner := "#!/usr/bin/env bash\nprintf '%s\\n' \"$PWD\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(fixture, "run.sh"), []byte(runner), 0700); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(root, "runner.tar.gz")
	if out, err := exec.Command("tar", "czf", archive, "-C", fixture, ".").CombinedOutput(); err != nil {
		t.Fatalf("create runner archive: %v\n%s", err, out)
	}

	// Use a local runner archive instead of downloading or contacting GitHub.
	curl := fmt.Sprintf("#!/usr/bin/env bash\ncp \"$RUNNER_ARCHIVE\" actions-runner-linux-x64-%s.tar.gz\n", runnerVersion)
	if err := os.WriteFile(filepath.Join(bin, "curl"), []byte(curl), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", startupScript("dGVzdA=="))
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TMPDIR="+scratch,
		"RUNNER_ARCHIVE="+archive,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("startup script: %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 3 || lines[1] != "--jitconfig" || lines[2] != "dGVzdA==" {
		t.Fatalf("runner output = %q, want working directory and JIT arguments", out)
	}
	// Resolve macOS's /var -> /private/var symlink before comparing paths.
	wantParent, err := filepath.EvalSymlinks(scratch)
	if err != nil {
		t.Fatal(err)
	}
	gotParent, err := filepath.EvalSymlinks(filepath.Dir(lines[0]))
	if err != nil {
		t.Fatal(err)
	}
	if gotParent != wantParent {
		t.Errorf("runner directory = %q, want a private directory under %q", lines[0], scratch)
	}
}
