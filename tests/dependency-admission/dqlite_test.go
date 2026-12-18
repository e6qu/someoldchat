package main

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

// Run the actual workflow step against a fake package manager. In particular,
// apt-get update normally exits zero on an unavailable index. The test only
// reports that outage to a caller that requested strict index checking.
func TestDqlitePackageFetches(t *testing.T) {
	workflow, err := parseWorkflow("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var install string
	for _, step := range workflow.Jobs["dqlite"].Steps {
		if strings.Contains(step.Run, "ppa:dqlite/dev") {
			install = step.Run
		}
	}
	if install == "" {
		t.Fatal("missing dqlite package setup")
	}
	const fixture = `
sleep() { echo "wait $1"; }
failures=0
sudo() {
  local stage command="$*"
  case "$*" in
    add-apt-repository*--no-update*) stage=repository ;;
    apt-get*update*)
      stage=index
      if [[ "$*" != *APT::Update::Error-Mode=any* ]]; then
        echo ignored-index-error
        return 0
      fi ;;
    "apt-get install "*--download-only*)
      stage=download
      packages="${command#*--download-only }" ;;
    "apt-get install "*--no-download*)
      stage=install
      [[ -n "$packages" && "$packages" == "${command#*--no-download }" ]] || return 42 ;;
    *) echo "unexpected command $*" >&2; return 42 ;;
  esac
  echo "$stage"
  if [[ "$stage" == "$OUTAGE" && $failures -lt $FAIL_COUNT ]]; then
    failures=$((failures+1))
    return 100
  fi
  return 0
}
`
	for _, tc := range []struct {
		stage, failures, want string
		success               bool
	}{
		{"none", "0", "repository index download install", true},
		{"repository", "1", "repository wait 15 repository index download install", true},
		{"index", "2", "repository index wait 15 index wait 45 index download install", true},
		{"download", "1", "repository index download wait 15 download install", true},
		{"repository", "3", "repository wait 15 repository wait 45 repository", false},
		{"index", "3", "repository index wait 15 index wait 45 index", false},
		{"download", "3", "repository index download wait 15 download wait 45 download", false},
		{"install", "1", "repository index download install", false},
	} {
		t.Run(tc.stage+"-"+tc.failures, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "bash", "-e", "-c", fixture+install)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{"PATH=" + cmd.Dir, "OUTAGE=" + tc.stage, "FAIL_COUNT=" + tc.failures}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if !tc.success && (cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 100) {
				t.Fatalf("expected the package manager failure to propagate, got %v\n%s", err, stderr.String())
			}
			if (err == nil) != tc.success || strings.Join(strings.Fields(string(out)), " ") != tc.want {
				t.Fatalf("got %q (%v), want %q (success=%t)\n%s", out, err, tc.want, tc.success, stderr.String())
			}
		})
	}
}
