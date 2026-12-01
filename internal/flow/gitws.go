package flow

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

var gitKindMap = map[string]string{
	"M": "수정", "A": "신규", "D": "삭제", "R": "수정", "??": "신규", "T": "수정",
}

// GitWS tracks git working tree state, diffs, patch archives, and resets inside Workspace.
type GitWS struct {
	cfg Settings
}

func NewGitWS(cfg Settings) *GitWS {
	return &GitWS{cfg: cfg}
}

func (g *GitWS) git(repo string, check bool, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	full := append([]string{"-C", filepath.Join(g.cfg.Workspace, repo), "-c", "core.quotepath=off"}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C.UTF-8")
	out, err := cmd.CombinedOutput()
	if check && err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return "", fmt.Errorf("git %s (%s): %s", args[0], repo, msg)
	}
	return string(out), nil
}

func (g *GitWS) Head(repo string) (string, error) {
	out, err := g.git(repo, true, "rev-parse", "--short", "HEAD")
	return strings.TrimSpace(out), err
}

func (g *GitWS) Status(repo string) ([]FileEntry, error) {
	out, err := g.git(repo, true, "status", "--porcelain", "-uall")
	if err != nil {
		return nil, err
	}
	var entries []FileEntry
	for _, line := range strings.Split(out, "\n") {
		if len(line) < 4 {
			continue
		}
		code, p := line[:2], line[3:]
		if _, after, ok := strings.Cut(p, " -> "); ok {
			p = after
		}
		p = strings.Trim(p, `"`)
		key := strings.TrimSpace(code)
		if code == "??" {
			key = "??"
		} else if len(key) > 0 {
			key = key[:1]
		} else {
			key = "M"
		}
		kind := gitKindMap[key]
		if kind == "" {
			kind = "수정"
		}
		entries = append(entries, FileEntry{Repo: repo, Path: p, Kind: kind})
	}
	return entries, nil
}

func (g *GitWS) AllStatus() ([]FileEntry, error) {
	var all []FileEntry
	for _, repo := range g.cfg.Repos {
		st, err := g.Status(repo)
		if err != nil {
			return nil, err
		}
		all = append(all, st...)
	}
	return all, nil
}

func (g *GitWS) tracked(repo, p string) bool {
	out, _ := g.git(repo, false, "ls-files", "--", p)
	return strings.TrimSpace(out) != ""
}

func (g *GitWS) Diff(repo string) (string, error) {
	base, err := g.git(repo, true, "diff", "HEAD", "--no-color")
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	sb.WriteString(base)
	st, err := g.Status(repo)
	if err != nil {
		return sb.String(), nil
	}
	for _, f := range st {
		if f.Kind == "신규" && !g.tracked(repo, f.Path) {
			extra, _ := g.git(repo, false, "diff", "--no-color", "--no-index", "--", "/dev/null", f.Path)
			sb.WriteString(extra)
		}
	}
	return sb.String(), nil
}

func (g *GitWS) AllDiff() (map[string]string, error) {
	out := make(map[string]string, len(g.cfg.Repos))
	for _, repo := range g.cfg.Repos {
		d, err := g.Diff(repo)
		if err != nil {
			return nil, err
		}
		out[repo] = d
	}
	return out, nil
}

func (g *GitWS) Archive(destDir string) (map[string]map[string]int, error) {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, err
	}
	info := make(map[string]map[string]int)
	for _, repo := range g.cfg.Repos {
		st, err := g.Status(repo)
		if err != nil || len(st) == 0 {
			continue
		}
		d, err := g.Diff(repo)
		if err == nil {
			_ = os.WriteFile(filepath.Join(destDir, repo+".patch"), []byte(d), 0o644)
		}
		var newFiles []string
		for _, f := range st {
			if f.Kind == "신규" && !g.tracked(repo, f.Path) {
				newFiles = append(newFiles, f.Path)
			}
		}
		if len(newFiles) > 0 {
			tarPath := filepath.Join(destDir, repo+"-new-files.tar.gz")
			if err := writeNewFilesTar(filepath.Join(g.cfg.Workspace, repo), newFiles, tarPath); err == nil {
				// ok
			}
		}
		info[repo] = map[string]int{"files": len(st), "new_files": len(newFiles)}
	}
	return info, nil
}

func writeNewFilesTar(repoRoot string, relFiles []string, tarPath string) error {
	f, err := os.Create(tarPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	gz := gzip.NewWriter(f)
	defer func() { _ = gz.Close() }()
	tw := tar.NewWriter(gz)
	defer func() { _ = tw.Close() }()

	for _, rel := range relFiles {
		full := filepath.Join(repoRoot, filepath.FromSlash(rel))
		st, err := os.Stat(full)
		if err != nil || st.IsDir() {
			continue
		}
		hdr, err := tar.FileInfoHeader(st, "")
		if err != nil {
			continue
		}
		hdr.Name = rel
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		src, err := os.Open(full)
		if err != nil {
			return err
		}
		_, cpErr := io.Copy(tw, src)
		_ = src.Close()
		if cpErr != nil {
			return cpErr
		}
	}
	return nil
}

func (g *GitWS) Reset() error {
	for _, repo := range g.cfg.Repos {
		if _, err := g.git(repo, true, "reset", "--hard", "-q", "HEAD"); err != nil {
			return err
		}
		if _, err := g.git(repo, true, "clean", "-fdq"); err != nil {
			return err
		}
	}
	return nil
}

func (g *GitWS) Clean() bool {
	st, err := g.AllStatus()
	return err == nil && len(st) == 0
}
