package tests

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestReleaseVCSStampIgnoresTopLevelDistOnly(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}

	repoRoot := findRepoRoot(t)
	gitignoreBytes, err := os.ReadFile(filepath.Join(repoRoot, ".gitignore"))
	if err != nil {
		t.Fatalf("read .gitignore: %v", err)
	}

	dir := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return string(out)
	}
	buildMeta := func(binName string) string {
		t.Helper()
		binPath := filepath.Join(dir, "dist", binName)
		if runtime.GOOS == "windows" {
			binPath += ".exe"
		}
		cmd := exec.Command("go", "build", "-o", binPath, ".")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go build failed: %v\n%s", err, out)
		}
		metaCmd := exec.Command("go", "version", "-m", binPath)
		metaCmd.Dir = dir
		out, err := metaCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go version -m failed: %v\n%s", err, out)
		}
		return string(out)
	}

	writeFile(".gitignore", string(gitignoreBytes))
	writeFile("go.mod", "module example.com/stampcheck\n\ngo 1.23\n")
	writeFile("main.go", "package main\nfunc main() {}\n")

	runGit("init")
	runGit("config", "user.name", "Test User")
	runGit("config", "user.email", "test@example.com")
	runGit("add", ".gitignore", "go.mod", "main.go")
	runGit("commit", "-m", "initial")

	// Simulate GoReleaser writing generated dist/ metadata before go build.
	writeFile("dist/metadata.json", `{"project_name":"yeoul"}`)
	cleanMeta := buildMeta("clean")
	if !strings.Contains(cleanMeta, "vcs.modified=false") {
		t.Fatalf("expected vcs.modified=false with untracked dist/metadata.json, got:\n%s", cleanMeta)
	}

	// Only top-level /dist/ should be ignored; nested dist/ paths remain visible.
	writeFile("sub/dist/keep.txt", "nested\n")
	statusOut := runGit("status", "--porcelain")
	if !strings.Contains(statusOut, "sub/") {
		t.Fatalf("expected nested sub/dist/ to remain untracked, got status:\n%s", statusOut)
	}
	if err := os.RemoveAll(filepath.Join(dir, "sub")); err != nil {
		t.Fatalf("remove sub/: %v", err)
	}

	// Genuine tracked-source modifications must still produce vcs.modified=true.
	writeFile("main.go", "package main\nfunc main() { println(\"dirty\") }\n")
	dirtyMeta := buildMeta("dirty")
	if !strings.Contains(dirtyMeta, "vcs.modified=true") {
		t.Fatalf("expected vcs.modified=true after tracked source modification, got:\n%s", dirtyMeta)
	}
}

func findRepoRoot(t *testing.T) string {
	t.Helper()
	cmd := exec.Command("git", "rev-parse", "--show-toplevel")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git rev-parse --show-toplevel: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}
