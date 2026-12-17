package coord

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/model"
)

// gitRepoAt is gitRepo at dir, which it makes.
func gitRepoAt(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		p := filepath.Join(dir, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-qm", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
}

// An app and the library it patches in by a relative path, side by side,
// the library unpushed with an uncommitted change.
func withFixture(t *testing.T) (app, lib string) {
	base := t.TempDir()
	app, lib = filepath.Join(base, "app"), filepath.Join(base, "lib")
	gitRepoAt(t, app, map[string]string{"Dockerfile": "FROM alpine\n", "run.sh": "cat ../lib/version\n"})
	gitRepoAt(t, lib, map[string]string{"version": "committed\n"})
	if err := os.WriteFile(filepath.Join(lib, "version"), []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lib, "new-file"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return app, lib
}

func TestShipProjectShipsWithReposAndTheirUncommittedChanges(t *testing.T) {
	app, lib := withFixture(t)
	state := t.TempDir()
	j := model.Job{Command: "sh run.sh", WorkDir: app, WithDirs: []string{"../lib"}}
	if _, err := ShipProject(context.Background(), NewClient(state), nil, &j); err != nil {
		t.Fatal(err)
	}
	if j.Here || j.Container == nil {
		t.Fatalf("not shipped: here=%v", j.Here)
	}
	if j.RepoPath != "app" || len(j.With) != 1 {
		t.Fatalf("repo path %q with %+v", j.RepoPath, j.With)
	}
	w := j.With[0]
	if w.Path != "lib" || w.Dir != lib || w.SnapshotRef != j.SnapshotRef+"-with-1" || w.RepoID != gitship.RepoID(lib) || w.Name() != "TAKT_WITH_LIB" {
		t.Fatalf("with %+v", w)
	}
	// The coordinator's copy of the library has its working tree as it is.
	bare := filepath.Join(state, "repos", w.RepoID+".git")
	for file, want := range map[string]string{"version": "uncommitted\n", "new-file": "untracked\n"} {
		out, err := exec.Command("git", "-C", bare, "show", w.SnapshotRef+":"+file).Output()
		if err != nil || string(out) != want {
			t.Fatalf("%s in the shipped library: %q %v", file, out, err)
		}
	}
	if err := checkWith(&j); err != nil {
		t.Fatalf("the coordinator refuses what the client made: %v", err)
	}
}

// Two worktrees of one repository share its mirror, so each must still
// ship under a ref of its own: the job's checkout gets its own commit and
// changes, and the --with checkout gets the other worktree's.
func TestShipProjectWithAnotherWorktreeOfTheSameRepository(t *testing.T) {
	base := t.TempDir()
	app, other := filepath.Join(base, "app"), filepath.Join(base, "app-before")
	gitRepoAt(t, app, map[string]string{"Dockerfile": "FROM alpine\n", "version": "first\n"})
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	write := func(dir, rel, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(app, "worktree", "add", "-q", "--detach", other)
	// The job's worktree moves on a commit; the other stays behind.
	write(app, "version", "second\n")
	git(app, "commit", "-qam", "second")
	write(app, "Dockerfile", "FROM alpine:app\n")
	write(app, "app-new", "untracked in app\n")
	write(other, "Dockerfile", "FROM alpine:other\n")
	write(other, "other-new", "untracked in other\n")
	if gitship.RepoID(app) != gitship.RepoID(other) {
		t.Fatal("the fixture's worktrees don't share a mirror")
	}

	state := t.TempDir()
	j := model.Job{Command: "true", WorkDir: app, WithDirs: []string{"../app-before"}}
	if _, err := ShipProject(context.Background(), NewClient(state), nil, &j); err != nil {
		t.Fatal(err)
	}
	if j.RepoPath != "app" || len(j.With) != 1 || j.With[0].Path != "app-before" {
		t.Fatalf("repo path %q with %+v", j.RepoPath, j.With)
	}
	w := j.With[0]
	if w.SnapshotRef == j.SnapshotRef || w.Commit == j.GitCommit {
		t.Fatalf("both checkouts ship as one: %s %s", w.SnapshotRef, w.Commit)
	}
	if err := checkWith(&j); err != nil {
		t.Fatal(err)
	}
	// A worker checks both out of the one mirror, each from its own ref.
	remote := filepath.Join(state, "repos", j.RepoID+".git")
	cache, root := t.TempDir(), t.TempDir()
	for _, c := range []struct {
		ref, dir string
		want     map[string]string
		absent   string
	}{
		{j.SnapshotRef, "app", map[string]string{"version": "second\n", "Dockerfile": "FROM alpine:app\n", "app-new": "untracked in app\n"}, "other-new"},
		{w.SnapshotRef, "app-before", map[string]string{"version": "first\n", "Dockerfile": "FROM alpine:other\n", "other-new": "untracked in other\n"}, "app-new"},
	} {
		dir := filepath.Join(root, c.dir)
		if err := gitship.WorkerCheckoutAt(cache, j.RepoID, remote, c.ref, dir); err != nil {
			t.Fatal(err)
		}
		for file, want := range c.want {
			if data, err := os.ReadFile(filepath.Join(dir, file)); err != nil || string(data) != want {
				t.Errorf("%s/%s: %q %v, want %q", c.dir, file, data, err, want)
			}
		}
		if _, err := os.Stat(filepath.Join(dir, c.absent)); err == nil {
			t.Errorf("%s has the other worktree's %s", c.dir, c.absent)
		}
	}
}

func TestShipProjectReadsWithFromTaktYML(t *testing.T) {
	app, lib := withFixture(t)
	if err := os.WriteFile(filepath.Join(app, "takt.yml"), []byte("with: ../lib\njobs:\n  test:\n    run: sh run.sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	j := model.Job{Command: "sh run.sh", WorkDir: app}
	if _, err := ShipProject(context.Background(), NewClient(t.TempDir()), nil, &j); err != nil {
		t.Fatal(err)
	}
	if len(j.With) != 1 || j.With[0].Dir != lib {
		t.Fatalf("with %+v", j.With)
	}
}

func TestShipProjectRefusesWithThatIsNoRepository(t *testing.T) {
	app, _ := withFixture(t)
	plain := filepath.Join(filepath.Dir(app), "plain")
	_ = os.MkdirAll(plain, 0o755)
	for dir, want := range map[string]string{
		"../plain":   "is not in a git repository",
		"../missing": "no such folder",
		".":          "is the job's own repository",
	} {
		j := model.Job{Command: "true", WorkDir: app, WithDirs: []string{dir}}
		_, err := ShipProject(context.Background(), NewClient(t.TempDir()), nil, &j)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("--with %s: got %v, want %q", dir, err, want)
		}
	}
}

func TestDedupeKeyFollowsTheWithRepos(t *testing.T) {
	base := model.Job{Command: "cargo test", GitCommit: "abc", SnapshotRef: "refs/takt/snap-1", RepoPath: "app",
		With: []model.WithRepo{{Path: "lib", RepoID: "lib-1", SnapshotRef: "refs/takt/snap-1", Commit: "c1"}}}
	k := dedupeKey(base)
	without := base
	without.With, without.RepoPath = nil, ""
	if k == dedupeKey(without) {
		t.Fatal("building against a library is the same run as building without it")
	}
	other := base
	other.With = []model.WithRepo{{Path: "lib", RepoID: "lib-1", SnapshotRef: "refs/takt/snap-2", Commit: "c2"}}
	if dedupeKey(other) == k {
		t.Fatal("another snapshot of the library kept the key")
	}
	elsewhere := base
	elsewhere.With = []model.WithRepo{{Path: "libs/lib", RepoID: "lib-1", SnapshotRef: "refs/takt/snap-1", Commit: "c1"}}
	if dedupeKey(elsewhere) == k {
		t.Fatal("the library in another place kept the key")
	}
	same := base
	same.With = []model.WithRepo{{Path: "lib", RepoID: "lib-2", SnapshotRef: "refs/takt/snap-9", Commit: "c1", Dir: "/elsewhere/lib"}}
	if dedupeKey(same) != k {
		t.Fatal("the same library code from another checkout is another run")
	}
}

func TestCheckWithRefusesPlacesOutsideTheJob(t *testing.T) {
	ok := model.WithRepo{Path: "lib", RepoID: "lib-1", SnapshotRef: "refs/takt/snap-1"}
	for name, j := range map[string]model.Job{
		"repo path up":   {SnapshotRef: "refs/takt/snap-1", RepoPath: "../app", With: []model.WithRepo{ok}},
		"with path up":   {SnapshotRef: "refs/takt/snap-1", RepoPath: "app", With: []model.WithRepo{{Path: "../../etc", RepoID: "x", SnapshotRef: "refs/takt/snap-1"}}},
		"absolute":       {SnapshotRef: "refs/takt/snap-1", RepoPath: "app", With: []model.WithRepo{{Path: "/etc", RepoID: "x", SnapshotRef: "refs/takt/snap-1"}}},
		"bad repo id":    {SnapshotRef: "refs/takt/snap-1", RepoPath: "app", With: []model.WithRepo{{Path: "lib", RepoID: "../x", SnapshotRef: "refs/takt/snap-1"}}},
		"bad ref":        {SnapshotRef: "refs/takt/snap-1", RepoPath: "app", With: []model.WithRepo{{Path: "lib", RepoID: "x", SnapshotRef: "refs/heads/main"}}},
		"onto the job's": {SnapshotRef: "refs/takt/snap-1", RepoPath: "app", With: []model.WithRepo{{Path: "app", RepoID: "x", SnapshotRef: "refs/takt/snap-1"}}},
	} {
		if err := checkWith(&j); err == nil {
			t.Errorf("%s: allowed", name)
		}
	}
	here := model.Job{Here: true, WorkDir: "/src/app", WithDirs: []string{"../lib"}, RepoPath: "app", With: []model.WithRepo{ok}}
	if err := checkWith(&here); err != nil || here.With != nil || here.RepoPath != "" {
		t.Fatalf("--here: %v %+v", err, here)
	}
	if len(here.Env) != 1 || here.Env[0] != "TAKT_WITH_LIB="+filepath.Clean("/src/lib") {
		t.Fatalf("--here env %v", here.Env)
	}
}

func TestArtifactsOfAWithJobAreFromItsOwnCheckout(t *testing.T) {
	j := model.Job{SnapshotRef: "refs/takt/snap-1", RepoID: "app-1", RepoPath: "app", WorkSubdir: "crates/cli",
		With: []model.WithRepo{{Path: "lib"}}, Artifacts: []string{"target/*.txt"}}
	if got := workerArtifactPatterns(j); len(got) != 1 || got[0] != "app/crates/cli/target/*.txt" {
		t.Fatalf("patterns %v", got)
	}
	j.WorkSubdir = ""
	if got := workerArtifactPatterns(j); got[0] != "app/target/*.txt" {
		t.Fatalf("patterns %v", got)
	}
}

// An app with a library checked out as a submodule, the library with an
// uncommitted change: the job's checkout holds the library's files, not only
// the commit the app points to.
func TestShipProjectShipsCheckedOutSubmodulesInsideTheCheckout(t *testing.T) {
	base := t.TempDir()
	app, lib := filepath.Join(base, "app"), filepath.Join(base, "lib")
	gitRepoAt(t, lib, map[string]string{"version": "committed\n"})
	gitRepoAt(t, app, map[string]string{"Dockerfile": "FROM alpine\n"})
	for _, args := range [][]string{
		{"-c", "protocol.file.allow=always", "submodule", "add", "-q", lib, "plugins/lib"},
		{"-c", "protocol.file.allow=always", "submodule", "add", "-q", lib, "plugins/optional"},
		{"submodule", "deinit", "-f", "--", "plugins/optional"},
		{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-qm", "lib"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", app}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	// The second plugin is tracked but not checked out. Never fetch it
	// or include a placeholder in the snapshot's two initialized entries.
	sub := filepath.Join(app, "plugins", "lib")
	if out, err := exec.Command("git", "-C", sub, "-c", "protocol.file.allow=always", "submodule", "add", "-q", lib, "nested lib").CombinedOutput(); err != nil {
		t.Fatalf("nested: %s %v", out, err)
	}
	if err := os.WriteFile(filepath.Join(sub, "nested lib", "new"), []byte("nested edit"), 0644); err != nil {
		t.Fatal(err)
	}
	// Simulate a private origin unavailable to every worker.
	if err := exec.Command("git", "-C", sub, "remote", "set-url", "origin", "https://private.invalid/example.git").Run(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "version"), []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	j := model.Job{Command: "cat plugins/lib/version", WorkDir: app}
	if _, err := ShipProject(context.Background(), NewClient(state), nil, &j); err != nil {
		t.Fatal(err)
	}
	if j.RepoPath != "" || len(j.With) != 2 {
		t.Fatalf("repo path %q with %+v", j.RepoPath, j.With)
	}
	w := j.With[0]
	nested := j.With[1]
	if nested.Path != "plugins/lib/nested lib" {
		t.Fatalf("nested: %+v", nested)
	}
	if data, err := exec.Command("git", "-C", filepath.Join(state, "repos", nested.RepoID+".git"), "show", nested.SnapshotRef+":new").Output(); err != nil || string(data) != "nested edit" {
		t.Fatalf("nested snapshot %s %v", data, err)
	}
	if !w.Submodule || w.Path != "plugins/lib" || w.SnapshotRef != j.SnapshotRef+"-sub-1" || w.RepoID != gitship.RepoID(w.Dir) {
		t.Fatalf("with %+v", w)
	}
	out, err := exec.Command("git", "-C", filepath.Join(state, "repos", w.RepoID+".git"), "show", w.SnapshotRef+":version").Output()
	if err != nil || string(out) != "uncommitted\n" {
		t.Fatalf("version in the shipped submodule: %q %v", out, err)
	}
	if err := checkWith(&j); err != nil {
		t.Fatalf("the coordinator refuses what the client made: %v", err)
	}
}

func TestCheckWithKeepsSubmodulesInsideTheCheckout(t *testing.T) {
	ref := "refs/takt/snap-1"
	sub := func(p string) model.WithRepo {
		return model.WithRepo{Path: p, RepoID: "0123456789abcdef", SnapshotRef: ref + "-sub-1", Submodule: true}
	}
	lib := model.WithRepo{Path: "lib", RepoID: "fedcba9876543210", SnapshotRef: ref + "-with-1"}
	for _, tc := range []struct {
		name     string
		repoPath string
		with     []model.WithRepo
		ok       bool
	}{
		{"only submodules: the checkout is the root", "app", []model.WithRepo{sub("plugins/a")}, true},
		{"a submodule inside the checkout, a library beside it", "app", []model.WithRepo{lib, sub("app/plugins/a")}, true},
		{"a submodule beside the checkout", "app", []model.WithRepo{lib, sub("plugins/a")}, false},
	} {
		j := model.Job{SnapshotRef: ref, RepoPath: tc.repoPath, With: tc.with}
		if err := checkWith(&j); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}
