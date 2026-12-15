// Package mutation asks the question a green suite cannot answer about itself:
// if the guard were gone, would anything notice?
//
// Seven functional holes reached main in one stretch of this project, and they
// were not caught by a missing test — they were passed by tests that asserted
// the defect. A test that calls an operation as an administrator and checks it
// succeeds keeps passing when the authorization in front of it is deleted. The
// authorization matrix in tests/authorization was built to close that, and this
// gate is what proves the matrix has teeth: it removes each guard in turn and
// requires the suite to fail.
//
// It is not part of `make check`. Each mutant is a separate compile-and-run of
// the suites below, and there are hundreds. `make test-mutation` runs it,
// check-full includes that, and CI gives it a job of its own — putting it in the
// job that already spends most of its twenty minutes on the race suite would
// cancel a healthy gate rather than report one.
//
// SAMEOLDCHAT_MUTATION_ONLY=OpenAppMessages,ownedDialog (comma-separated
// operation names, as the survivor report prints them) judges only those
// operations and reports each one's verdict instead of applying the ceiling.
package mutation

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// killers are the packages a removed guard must be noticed by, CHEAPEST FIRST.
// The matrix is the one built for this, and the service and API suites are
// included because a guard those cover and the matrix does not is still a guard
// under test — the question is whether anything notices, not whether one chosen
// suite does.
//
// They are run in order and stop at the first that notices, which is not a
// shortcut but the definition: a mutant is killed if ANY suite fails, so once
// one has, the rest cannot change the verdict. Running all three every time
// spent the cost of the slowest answer on questions already answered — most
// mutants die to the matrix, and the sweep was taking over half an hour on CI
// for that. Only a survivor pays for every package, which is exactly the case
// where every package is needed.
var killers = []string{"./tests/authorization", "./internal/api/slack", "./internal/service"}

// guardPrefixes name the authorization helpers. A guard is recognised by the
// shape of its name, which is a real limit: an authorization check written
// under some other name is invisible here. It is stated rather than pretended
// away, and the prefix set widens when one arrives that it misses.
var guardPrefixes = []string{"require", "authorize"}

type site struct {
	file   string
	line   int
	guard  string
	inside string
	start  int
	end    int
	// keep replaces the guard in the mutant: a blank assignment of the guard
	// call's arguments, so a value loaded only to hand to the guard (the
	// actor's membership, the workflow it checks) is still used and the
	// mutant compiles. Without it such a mutant failed with "declared and not
	// used" and its guard went unjudged. Evaluating the arguments decides
	// nothing: the guard's own check is what is gone.
	keep string
}

func (s site) String() string {
	return fmt.Sprintf("%s:%d %s in %s", s.file, s.line, s.guard, s.inside)
}

// operation is every guard standing in front of one function. The mutant
// deletes all of them at once, and that is deliberate.
//
// Deleting guards one at a time answers a different and much weaker question.
// Where a function holds two — DispatchSlashCommand checks workspace
// membership and then conversation membership — removing either leaves the
// other to refuse, so each survives on its own while the operation is in fact
// guarded and asserted. A per-guard sweep reported 127 such survivors and
// called every one of them "an operation whose authorization no test asserts",
// which was measuring redundancy and reporting it as absence.
//
// Deleting the whole set asks the question worth asking: with nothing left in
// front of this operation, does any suite notice?
type operation struct {
	file   string
	name   string
	guards []site
}

func (o operation) String() string {
	names := make([]string, 0, len(o.guards))
	for _, guard := range o.guards {
		names = append(names, fmt.Sprintf("%s:%d %s", o.file, guard.line, guard.guard))
	}
	return o.name + " [" + strings.Join(names, ", ") + "]"
}

// groupByOperation collects the guards of each function, in the order they
// appear, so a mutant can delete them from the bottom up without invalidating
// the offsets above it.
func groupByOperation(sites []site) []operation {
	order := make([]string, 0)
	seen := map[string]*operation{}
	for _, guard := range sites {
		key := guard.file + "\x00" + guard.inside
		existing, ok := seen[key]
		if !ok {
			existing = &operation{file: guard.file, name: guard.inside}
			seen[key] = existing
			order = append(order, key)
		}
		existing.guards = append(existing.guards, guard)
	}
	grouped := make([]operation, 0, len(order))
	for _, key := range order {
		grouped = append(grouped, *seen[key])
	}
	return grouped
}

// findGuardSites returns every `if err := m.<guard>(...); err != nil { ... }`
// in the service package.
//
// Only that form is mutated. A guard called as a plain assignment is counted
// separately and reported, because deleting one would leave its result
// unbound and the mutant would fail to compile — which proves nothing. The
// count is printed rather than dropped silently.
func findGuardSites(t *testing.T, root string) (sites []site, unmutatable int) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(root, "internal", "service", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		source, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, path, source, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			t.Fatal(err)
		}
		var enclosing string
		ast.Inspect(parsed, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.FuncDecl:
				enclosing = node.Name.Name
			case *ast.IfStmt:
				if node.Init == nil {
					return true
				}
				assign, ok := node.Init.(*ast.AssignStmt)
				if !ok {
					return true
				}
				name, ok := guardCallName(assign)
				if !ok {
					return true
				}
				start := fset.Position(node.Pos())
				end := fset.Position(node.End())
				sites = append(sites, site{
					file: relative, line: start.Line, guard: name, inside: enclosing,
					start: start.Offset, end: end.Offset, keep: keptArguments(fset, source, assign),
				})
			}
			return true
		})
		unmutatable += countPlainGuardAssignments(fset, parsed)
	}
	sort.Slice(sites, func(i, j int) bool {
		if sites[i].file != sites[j].file {
			return sites[i].file < sites[j].file
		}
		return sites[i].line < sites[j].line
	})
	return sites, unmutatable
}

// keptArguments renders the statement that stands in for a removed guard: a
// block "{ _, _ = a, b }" over the guard call's arguments, leaving out an
// untyped nil, which cannot be assigned to the blank identifier. It is a block
// because a guard can be an else-if, where only a block or an if may follow
// else; deleting such a guard outright left "else" to capture the statement
// after it, so the mutant changed more than the guard. A guard without
// arguments leaves an empty block.
func keptArguments(fset *token.FileSet, source []byte, assign *ast.AssignStmt) string {
	call := assign.Rhs[0].(*ast.CallExpr)
	var kept []string
	for _, argument := range call.Args {
		if ident, ok := argument.(*ast.Ident); ok && ident.Name == "nil" {
			continue
		}
		kept = append(kept, string(source[fset.Position(argument.Pos()).Offset:fset.Position(argument.End()).Offset]))
	}
	if len(kept) == 0 {
		return "{}"
	}
	return "{ " + strings.Repeat("_, ", len(kept)-1) + "_ = " + strings.Join(kept, ", ") + " }"
}

func guardCallName(assign *ast.AssignStmt) (string, bool) {
	if len(assign.Rhs) != 1 {
		return "", false
	}
	call, ok := assign.Rhs[0].(*ast.CallExpr)
	if !ok {
		return "", false
	}
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	name := selector.Sel.Name
	for _, prefix := range guardPrefixes {
		if strings.HasPrefix(name, prefix) {
			return name, true
		}
	}
	return "", false
}

// countPlainGuardAssignments counts guard calls that are statements in their
// own right rather than an if-init, which this gate cannot delete.
func countPlainGuardAssignments(fset *token.FileSet, parsed *ast.File) int {
	inIfInit := map[token.Pos]bool{}
	ast.Inspect(parsed, func(n ast.Node) bool {
		if stmt, ok := n.(*ast.IfStmt); ok && stmt.Init != nil {
			inIfInit[stmt.Init.Pos()] = true
		}
		return true
	})
	count := 0
	ast.Inspect(parsed, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || inIfInit[assign.Pos()] {
			return true
		}
		if _, ok := guardCallName(assign); ok {
			count++
		}
		return true
	})
	return count
}

type verdict int

const (
	killed verdict = iota
	survived
	didNotBuild
	harnessBroke
)

// TestEveryAuthorizationGuardIsLoadBearing deletes each guard and requires the
// suite to notice.
func TestEveryAuthorizationGuardIsLoadBearing(t *testing.T) {
	if os.Getenv("SAMEOLDCHAT_MUTATION") == "" {
		t.Skip("set SAMEOLDCHAT_MUTATION=1, or run `make test-mutation`: every guard is a separate compile and suite run")
	}
	root := repoRoot(t)
	found, unmutatable := findGuardSites(t, root)
	if len(found) == 0 {
		t.Fatal("no authorization guards were found at all, which means the scan is broken rather than that the service has none")
	}
	sites := groupByOperation(found)
	t.Logf("%d guards across %d operations; %d guard calls are not if-init form and are not mutated", len(found), len(sites), unmutatable)
	sites, filtered := onlyNamedOperations(t, sites, os.Getenv("SAMEOLDCHAT_MUTATION_ONLY"))
	// An existing test failure would otherwise kill every mutant that reaches
	// that suite, even when removing the guard has no effect on the result.
	for _, killer := range killers {
		if v, detail, _ := runKiller(root, "", killer); v != survived {
			t.Fatalf("unmodified suite %s failed before guard mutation: %s", killer, detail)
		}
	}

	type outcome struct {
		site    operation
		verdict verdict
		detail  string
	}
	results := make([]outcome, len(sites))
	work := make(chan int)
	var wait sync.WaitGroup
	// One worker per core, not per two. Each worker spends most of its time
	// waiting on a compile that is itself parallel, so half the cores meant a
	// two-core CI runner ran this almost entirely sequentially: 4m30s here on
	// twelve cores became 44m28s there, against a 45-minute budget. A gate that
	// passes by thirty-two seconds fails the week after and teaches people to
	// re-run CI rather than read it.
	workers := runtime.NumCPU()
	if workers < 1 {
		workers = 1
	}
	// Progress goes to stderr as it happens. Test logs are buffered until the
	// test ends, and a gate that prints nothing for a quarter of an hour is
	// indistinguishable from a hung one in a CI log.
	var done atomic.Int64
	for worker := 0; worker < workers; worker++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for index := range work {
				v, detail := runMutant(root, sites[index])
				results[index] = outcome{site: sites[index], verdict: v, detail: detail}
				if finished := done.Add(1); finished%25 == 0 || finished == int64(len(sites)) {
					fmt.Fprintf(os.Stderr, "mutation: %d/%d operations stripped and judged\n", finished, len(sites))
				}
			}
		}()
	}
	for index := range sites {
		work <- index
	}
	close(work)
	wait.Wait()

	var survivors, unbuildable, broken []string
	for _, result := range results {
		switch result.verdict {
		case survived:
			survivors = append(survivors, result.site.String())
		case didNotBuild:
			unbuildable = append(unbuildable, result.site.String()+": "+result.detail)
		case harnessBroke:
			broken = append(broken, result.site.String()+": "+result.detail)
		}
	}
	// Nothing below is believable if the machine gave out partway through.
	if len(broken) > 0 {
		t.Fatalf("%d mutants failed for reasons that are not about the mutant, so this run decides nothing:\n  %s",
			len(broken), strings.Join(broken, "\n  "))
	}
	// A mutant that does not compile proves nothing either way, and counting
	// it as killed is how a mutation score flatters itself. It fails the run:
	// the guard it stood for is unjudged. Each guard is replaced by a blank
	// use of its arguments (site.keep), so a value loaded only for a guard
	// does not stop its mutant building; ten operations once went unjudged
	// that way, three of them with no test behind their guard.
	if len(unbuildable) > 0 {
		t.Fatalf("%d mutants did not compile, so their guards are unjudged:\n  %s", len(unbuildable), strings.Join(unbuildable, "\n  "))
	}
	// A filtered run judges the operations it was asked about and nothing else.
	// The ceiling counts the whole service, so it cannot be applied to a subset:
	// every named survivor fails the run instead, which is the question a subset
	// is run to answer.
	if filtered {
		t.Logf("%d of %d named operations killed", len(sites)-len(survivors)-len(unbuildable), len(sites))
		for _, result := range results {
			if result.verdict == killed {
				t.Logf("killed: %s", result.site)
			}
		}
		if len(survivors) > 0 {
			t.Fatalf("%d named operations can lose every guard in front of them with the suite still green:\n  %s",
				len(survivors), strings.Join(survivors, "\n  "))
		}
		return
	}
	if len(survivors) > survivingGuardCeiling {
		t.Fatalf("%d operations can lose every guard in front of them with the suite still green, above the ceiling of %d. Each is an operation whose authorization no test asserts:\n  %s",
			len(survivors), survivingGuardCeiling, strings.Join(survivors, "\n  "))
	}
	if len(survivors) < survivingGuardCeiling {
		t.Fatalf("only %d operations survive losing every guard now: lower survivingGuardCeiling to %d, so the ground gained is kept",
			len(survivors), len(survivors))
	}
}

// onlyNamedOperations narrows the sweep to the operations named in
// SAMEOLDCHAT_MUTATION_ONLY, a comma-separated list of the enclosing function
// names the report prints (OpenAppMessages, ownedDialog, ...). It exists so a
// change that closes a few survivors can prove it without paying for the whole
// sweep. A name that matches no guarded operation fails the run rather than
// being dropped: a typo would otherwise report "every named operation killed"
// about nothing.
func onlyNamedOperations(t *testing.T, sites []operation, only string) ([]operation, bool) {
	t.Helper()
	if strings.TrimSpace(only) == "" {
		return sites, false
	}
	wanted := map[string]bool{}
	for _, name := range strings.Split(only, ",") {
		if name = strings.TrimSpace(name); name != "" {
			wanted[name] = false
		}
	}
	var chosen []operation
	for _, candidate := range sites {
		if _, ok := wanted[candidate.name]; ok {
			wanted[candidate.name] = true
			chosen = append(chosen, candidate)
		}
	}
	for name, matched := range wanted {
		if !matched {
			t.Fatalf("SAMEOLDCHAT_MUTATION_ONLY names %s, which is not a guarded operation in internal/service", name)
		}
	}
	t.Logf("SAMEOLDCHAT_MUTATION_ONLY: judging %d named operations; the survivor ceiling is not applied to a subset", len(chosen))
	return chosen, true
}

// runMutant strips every guard from one operation and reports whether anything
// noticed.
func runMutant(root string, target operation) (verdict, string) {
	original, err := os.ReadFile(filepath.Join(root, target.file))
	if err != nil {
		return didNotBuild, err.Error()
	}
	mutated := append([]byte{}, original...)
	// Bottom-up, so each deletion leaves the offsets above it untouched.
	for index := len(target.guards) - 1; index >= 0; index-- {
		guard := target.guards[index]
		if guard.end > len(mutated) {
			return didNotBuild, "guard range is outside the file"
		}
		mutated = append(append(append([]byte{}, mutated[:guard.start]...), guard.keep...), mutated[guard.end:]...)
	}
	dir, err := os.MkdirTemp("", "guard-mutant")
	if err != nil {
		return didNotBuild, err.Error()
	}
	defer os.RemoveAll(dir)
	replacement := filepath.Join(dir, filepath.Base(target.file))
	if err := os.WriteFile(replacement, mutated, 0o600); err != nil {
		return didNotBuild, err.Error()
	}
	overlay := filepath.Join(dir, "overlay.json")
	document := fmt.Sprintf("{%q:{%q:%q}}", "Replace", filepath.Join(root, target.file), replacement)
	if err := os.WriteFile(overlay, []byte(document), 0o600); err != nil {
		return didNotBuild, err.Error()
	}
	// Concurrent builds sharing one cache occasionally read an entry another
	// process has just evicted, which surfaces as "could not import ... no such
	// file or directory" and has nothing to do with the mutant. It is retried
	// rather than recorded, because recording it silently turns a killed mutant
	// into an undecided one — the second sweep reported 32 undecided and most
	// of them were this. Only a fault that survives every attempt stops the run.
	for _, killer := range killers {
		verdict, detail, decided := runKiller(root, overlay, killer)
		if decided {
			return verdict, detail
		}
	}
	// Every suite ran and none noticed.
	return survived, ""
}

// runKiller runs one suite against the mutant. The third result says whether
// the answer settles the mutant's fate: a failure kills it and a build problem
// or a broken toolchain stops it, while a pass only means this suite did not
// notice and the next one must be asked.
func runKiller(root, overlay, killer string) (verdict, string, bool) {
	var text string
	var runErr error
	for attempt := 0; attempt < mutantAttempts; attempt++ {
		// -p 1 keeps each killer to one build action at a time. The sweep already
		// runs one worker per core; without this each worker's `go test` also fans
		// its compiles across every core, so N workers demanded N×N compile threads
		// on N cores and spent the difference thrashing — most of the wall-clock on
		// a small CI runner. One build action per invocation makes the N workers add
		// up to N, not N². -vet=off drops the per-invocation vet pass, which is not
		// this gate's job — the vet gate covers it — and, more than speed, keeps a
		// vet complaint on a mutant from being counted as a test that killed it.
		args := []string{"test", "-count=1", "-p", "1", "-vet=off"}
		if overlay != "" {
			args = append(args, "-overlay="+overlay)
		}
		command := exec.Command("go", append(args, killer)...)
		command.Dir = root
		// The repository's own cache, which is what the Makefile builds
		// through. Sharing the developer's default cache means the sweep
		// races whatever else is compiling on the machine.
		command.Env = append(os.Environ(), "GOCACHE="+filepath.Join(root, ".cache", "go-build"))
		var output []byte
		output, runErr = command.CombinedOutput()
		text = string(output)
		if !looksLikeAToolchainFault(text) {
			break
		}
	}
	if fault, broken := toolchainFault(text); broken {
		return harnessBroke, fault, true
	}
	if strings.Contains(text, "[build failed]") {
		return didNotBuild, buildErrorLine(text), true
	}
	if runErr != nil {
		if overlay == "" {
			return harnessBroke, text, true
		}
		return killed, "", true
	}
	return survived, "", false
}

// mutantAttempts is how many times a mutant is retried when the toolchain
// itself failed rather than the mutant.
const mutantAttempts = 3

// toolchainFaults are failures of the machine or the build cache. A run that
// still shows one after every attempt decides nothing and says so, rather than
// producing a finished-looking report: the first sweep here filled the disk and
// reported 157 undecided mutants, several of which had in fact been killed.
var toolchainFaults = []string{
	"no space left on device",
	"too many open files",
	"cannot allocate memory",
	"signal: killed",
	"could not import",
}

func looksLikeAToolchainFault(text string) bool {
	_, broken := toolchainFault(text)
	return broken
}

func toolchainFault(text string) (string, bool) {
	for _, fault := range toolchainFaults {
		if strings.Contains(text, fault) {
			return fault, true
		}
	}
	return "", false
}

// buildErrorLine returns the compiler's own first complaint, which is what
// says whether the mutant was unbuildable for a reason worth knowing.
func buildErrorLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.Contains(trimmed, ".go:") && strings.Contains(trimmed, ": ") {
			return trimmed
		}
	}
	return "build failed with no compiler diagnostic"
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			// Go applies overlays to physical paths. A symlinked workspace
			// (including /tmp on macOS) otherwise tests the original file.
			physical, err := filepath.EvalSymlinks(dir)
			if err != nil {
				t.Fatal(err)
			}
			return physical
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test's working directory")
		}
		dir = parent
	}
}
