package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

var gitPath string

func findGit() string {
	if p, err := exec.LookPath("git"); err == nil {
		return p
	}
	if runtime.GOOS == "windows" {
		for _, base := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramW6432"), os.Getenv("ProgramFiles(x86)"), filepath.Join(os.Getenv("LocalAppData"), "Programs")} {
			if base == "" {
				continue
			}
			p := filepath.Join(base, "Git", "cmd", "git.exe")
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	return ""
}

type gitOpts struct {
	dir     string
	stdin   string
	env     []string
	timeout time.Duration
}

func gitRun(o gitOpts, args ...string) (string, error) {
	if gitPath == "" {
		gitPath = findGit()
		if gitPath == "" {
			return "", errors.New("не установлен компонент Git")
		}
	}
	if o.timeout == 0 {
		o.timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), o.timeout)
	defer cancel()
	full := append([]string{"-c", "core.quotepath=false", "-c", "core.longpaths=true", "-c", "core.safecrlf=false", "-c", "safe.directory=*"}, args...)
	cmd := exec.CommandContext(ctx, gitPath, full...)
	cmd.Dir = o.dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "GIT_OPTIONAL_LOCKS=0")
	cmd.Env = append(cmd.Env, o.env...)
	if o.stdin != "" {
		cmd.Stdin = strings.NewReader(o.stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	hide(cmd)
	err := cmd.Run()
	if err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return out.String(), errors.New(msg)
	}
	return out.String(), nil
}

func git(dir string, args ...string) (string, error) {
	out, err := gitRun(gitOpts{dir: dir}, args...)
	return strings.TrimRight(out, "\r\n"), err
}

func isRepo(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

func headSHA(dir string) string {
	s, err := git(dir, "rev-parse", "--verify", "-q", "HEAD")
	if err != nil {
		return ""
	}
	return s
}

func currentBranch(dir string) string {
	s, _ := git(dir, "symbolic-ref", "--short", "-q", "HEAD")
	return s
}

// inSpecialState — идёт слияние/перенос, начатые кем-то другим (например ИИ-агентом): не вмешиваемся.
func inSpecialState(dir string) bool {
	gd, err := git(dir, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return false
	}
	for _, n := range []string{"MERGE_HEAD", "rebase-merge", "rebase-apply", "CHERRY_PICK_HEAD", "REVERT_HEAD", "BISECT_LOG"} {
		if _, err := os.Stat(filepath.Join(gd, n)); err == nil {
			return true
		}
	}
	return false
}

type change struct {
	Code string `json:"code"` // A добавлен, M изменён, D удалён
	Path string `json:"path"`
}

func statusChanges(dir string) ([]change, error) {
	out, err := gitRun(gitOpts{dir: dir}, "status", "--porcelain=v1", "-z", "-uall")
	if err != nil {
		return nil, err
	}
	var res []change
	parts := strings.Split(out, "\x00")
	for i := 0; i < len(parts); i++ {
		e := parts[i]
		if len(e) < 4 {
			continue
		}
		xy, path := e[:2], e[3:]
		code := "M"
		switch {
		case xy == "??" || strings.Contains(xy, "A"):
			code = "A"
		case strings.Contains(xy, "D"):
			code = "D"
		}
		if strings.ContainsAny(xy, "RC") {
			i++ // следом идёт старое имя
		}
		res = append(res, change{code, path})
	}
	return res, nil
}

func fingerprint(dir string, ch []change) string {
	h := sha1.New()
	for _, c := range ch {
		fmt.Fprint(h, c.Code, c.Path)
		if fi, err := os.Stat(filepath.Join(dir, filepath.FromSlash(c.Path))); err == nil {
			fmt.Fprint(h, fi.Size(), fi.ModTime().UnixNano())
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

const excludeMarker = "# --- SiteHub: не сохранять ---"
const excludeBlock = excludeMarker + `
node_modules/
.env
.env.*
!.env.example
.next/
.cache/
.DS_Store
Thumbs.db
desktop.ini
`

func excludePath(dir string) string {
	p, err := git(dir, "rev-parse", "--git-path", "info/exclude")
	if err != nil {
		return ""
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	return p
}

func appendExclude(dir, text string) {
	p := excludePath(dir)
	if p == "" {
		return
	}
	os.MkdirAll(filepath.Dir(p), 0o755)
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	f.WriteString("\n" + text + "\n")
}

func ensureExcludes(dir string) {
	p := excludePath(dir)
	if b, _ := os.ReadFile(p); strings.Contains(string(b), excludeMarker) {
		return
	}
	appendExclude(dir, excludeBlock)
}

const maxFileSize = 95 << 20 // GitHub не принимает файлы больше 100 МБ

func autoMessage(ch []change, first bool) string {
	if first {
		return "Первая версия"
	}
	names := []string{}
	for i, c := range ch {
		if i == 3 {
			break
		}
		names = append(names, c.Path)
	}
	s := "Изменения: " + strings.Join(names, ", ")
	if len(ch) > 3 {
		s += " и ещё " + strconv.Itoa(len(ch)-3)
	}
	return s
}

// commitAll сохраняет всё текущее состояние папки как версию. Возвращает false, если сохранять нечего.
func commitAll(dir, message string, identity []string, allowEmpty bool) (bool, []string, error) {
	var warns []string
	ch, err := statusChanges(dir)
	if err != nil {
		return false, nil, err
	}
	kept := ch[:0]
	for _, c := range ch {
		if fi, err := os.Stat(filepath.Join(dir, filepath.FromSlash(c.Path))); err == nil && fi.Size() > maxFileSize && c.Code == "A" {
			appendExclude(dir, "/"+c.Path)
			warns = append(warns, fmt.Sprintf("Файл %s слишком большой (%d МБ) — он не сохраняется в версиях", c.Path, fi.Size()>>20))
			continue
		}
		kept = append(kept, c)
	}
	ch = kept
	if len(ch) == 0 && !allowEmpty {
		return false, warns, nil
	}
	if message == "" {
		message = autoMessage(ch, headSHA(dir) == "")
	}
	if _, err := git(dir, "add", "-A"); err != nil {
		return false, warns, err
	}
	args := append(identity, "commit", "-q", "--no-verify", "-m", message)
	if allowEmpty {
		args = append(args, "--allow-empty")
	}
	if _, err := git(dir, args...); err != nil {
		if strings.Contains(err.Error(), "nothing to commit") || strings.Contains(err.Error(), "nothing added") {
			return false, warns, nil
		}
		return false, warns, err
	}
	return true, warns, nil
}

type version struct {
	SHA     string `json:"sha"`
	Time    int64  `json:"time"`
	Subject string `json:"subject"`
	Files   int    `json:"files"`
}

func listVersions(dir string, limit int) []version {
	out, err := git(dir, "log", "--first-parent", "-n", strconv.Itoa(limit), "--format=%x1e%H%x1f%ct%x1f%s", "--name-only")
	if err != nil {
		return []version{}
	}
	res := []version{}
	for _, rec := range strings.Split(out, "\x1e") {
		lines := strings.Split(strings.TrimSpace(rec), "\n")
		f := strings.SplitN(lines[0], "\x1f", 3)
		if len(f) < 3 {
			continue
		}
		t, _ := strconv.ParseInt(f[1], 10, 64)
		n := 0
		for _, l := range lines[1:] {
			if strings.TrimSpace(l) != "" {
				n++
			}
		}
		res = append(res, version{f[0], t, f[2], n})
	}
	return res
}

func versionChanges(dir, sha string) ([]change, error) {
	out, err := git(dir, "show", "--first-parent", "--no-renames", "--name-status", "--format=", sha)
	if err != nil {
		return nil, err
	}
	res := []change{}
	for _, l := range strings.Split(out, "\n") {
		f := strings.SplitN(l, "\t", 2)
		if len(f) == 2 {
			res = append(res, change{f[0][:1], f[1]})
		}
	}
	return res, nil
}

func validSHA(s string) bool {
	if len(s) < 7 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

// restoreTo делает папку проекта точно такой, как в версии sha, и записывает это новой версией.
// История не переписывается, поэтому «вернуться обратно» всегда можно.
func restoreTo(dir, sha, message string, identity []string) (bool, error) {
	if _, err := git(dir, "cat-file", "-e", sha+"^{commit}"); err != nil {
		return false, errors.New("версия не найдена")
	}
	if _, err := git(dir, "read-tree", "--reset", "-u", sha); err != nil {
		return false, err
	}
	if out, _ := git(dir, "status", "--porcelain"); strings.TrimSpace(out) == "" {
		return false, nil
	}
	_, err := git(dir, append(identity, "commit", "-q", "--no-verify", "-m", message)...)
	return err == nil, err
}

// exportVersion раскладывает файлы версии в отдельную папку (для просмотра или публикации).
func exportVersion(dir, sha, dest string) error {
	os.RemoveAll(dest)
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	zp := dest + ".zip"
	defer os.Remove(zp)
	if _, err := git(dir, "archive", "--format=zip", "-o", zp, sha); err != nil {
		return err
	}
	zr, err := zip.OpenReader(zp)
	if err != nil {
		return err
	}
	defer zr.Close()
	root := filepath.Clean(dest) + string(os.PathSeparator)
	for _, f := range zr.File {
		target := filepath.Join(dest, filepath.FromSlash(f.Name))
		if !strings.HasPrefix(target, root) {
			continue
		}
		if f.FileInfo().IsDir() {
			os.MkdirAll(target, 0o755)
			continue
		}
		os.MkdirAll(filepath.Dir(target), 0o755)
		rc, err := f.Open()
		if err != nil {
			return err
		}
		w, err := os.Create(target)
		if err == nil {
			_, err = io.Copy(w, rc)
			w.Close()
		}
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func hasOrigin(dir string) string {
	u, err := git(dir, "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	return u
}

func humanGitError(err error) string {
	m := strings.ToLower(err.Error())
	switch {
	case strings.Contains(m, "could not resolve host"), strings.Contains(m, "failed to connect"), strings.Contains(m, "unable to access"), strings.Contains(m, "timed out"), strings.Contains(m, "could not read from remote"):
		return "нет связи с GitHub (проверьте интернет)"
	case strings.Contains(m, "authentication failed"), strings.Contains(m, "terminal prompts disabled"), strings.Contains(m, "could not read username"), strings.Contains(m, "403"):
		return "нужно заново войти в GitHub"
	case strings.Contains(m, "repository not found"):
		return "проект на GitHub не найден (его удалили или переименовали?)"
	case strings.Contains(m, "large file"), strings.Contains(m, "exceeds github"):
		return "в проекте есть файл больше 100 МБ — GitHub такие не принимает"
	case strings.Contains(m, "index.lock"):
		return "папка занята другой программой, попробую ещё раз"
	}
	if len(err.Error()) > 300 {
		return err.Error()[:300]
	}
	return err.Error()
}

// pushCurrent отправляет версии на GitHub. Если там появились чужие изменения — объединяет, отдавая приоритет этому компьютеру.
func pushCurrent(dir string, identity []string) error {
	br := currentBranch(dir)
	if br == "" {
		return nil
	}
	o := gitOpts{dir: dir, timeout: 10 * time.Minute}
	_, err := gitRun(o, "push", "-q", "-u", "origin", br)
	if err == nil {
		return nil
	}
	m := err.Error()
	if strings.Contains(m, "fetch first") || strings.Contains(m, "non-fast-forward") || strings.Contains(m, "rejected") {
		if _, e := gitRun(o, "fetch", "-q", "origin", br); e != nil {
			return e
		}
		args := append(identity, "merge", "-q", "--no-edit", "-X", "ours", "--allow-unrelated-histories", "-m", "Объединение с изменениями на GitHub", "origin/"+br)
		if _, e := git(dir, args...); e != nil {
			git(dir, "merge", "--abort")
			return e
		}
		_, err = gitRun(o, "push", "-q", "-u", "origin", br)
	}
	return err
}

func aheadOfRemote(dir string) bool {
	br := currentBranch(dir)
	if br == "" || headSHA(dir) == "" {
		return false
	}
	out, err := git(dir, "rev-list", "--count", "origin/"+br+"..HEAD")
	if err != nil {
		return true // на GitHub этой ветки ещё нет
	}
	return out != "0"
}

// pullIfBehind подтягивает изменения с GitHub, когда на компьютере нет ничего несохранённого.
func pullIfBehind(dir string) {
	br := currentBranch(dir)
	if br == "" {
		return
	}
	if _, err := gitRun(gitOpts{dir: dir, timeout: 5 * time.Minute}, "fetch", "-q", "origin", br); err != nil {
		return
	}
	git(dir, "merge", "-q", "--ff-only", "origin/"+br)
}
