package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

type Project struct {
	ID     string        `json:"id"`
	Name   string        `json:"name"`
	Path   string        `json:"path"`
	Deploy *DeployConfig `json:"deploy,omitempty"`

	mu        sync.Mutex // одна операция с папкой за раз
	st        sync.Mutex // защищает поля ниже
	status    string     // saved | pending | saving | local | error | missing | paused
	note      string
	warning   string
	head      string
	remote    string
	lastFP    string
	changedAt time.Time
	lastPush  time.Time
	lastFetch time.Time
}

type Settings struct {
	QuietSeconds int  `json:"quietSeconds"`
	Autostart    bool `json:"autostart"`
}

type Config struct {
	Projects []*Project `json:"projects"`
	Settings Settings   `json:"settings"`
}

var (
	cfgMu sync.Mutex
	cfg   = Config{Settings: Settings{QuietSeconds: 60}}
)

func dataDir() string {
	if d := os.Getenv("SITEHUB_DATA"); d != "" {
		return d
	}
	d, err := os.UserConfigDir()
	if err != nil {
		d = os.TempDir()
	}
	return filepath.Join(d, "SiteHub")
}

func loadConfig() {
	b, err := os.ReadFile(filepath.Join(dataDir(), "config.json"))
	if err == nil {
		json.Unmarshal(b, &cfg)
	} else {
		cfg.Settings.Autostart = runtime.GOOS == "windows" // при установке автозапуск включается
	}
	if cfg.Settings.QuietSeconds < 10 {
		cfg.Settings.QuietSeconds = 60
	}
}

func saveConfig() {
	os.MkdirAll(dataDir(), 0o755)
	b, _ := json.MarshalIndent(&cfg, "", "  ")
	tmp := filepath.Join(dataDir(), "config.json.tmp")
	if os.WriteFile(tmp, b, 0o600) == nil {
		os.Rename(tmp, filepath.Join(dataDir(), "config.json"))
	}
}

func projects() []*Project {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	return append([]*Project(nil), cfg.Projects...)
}

func findProject(id string) *Project {
	for _, p := range projects() {
		if p.ID == id {
			return p
		}
	}
	return nil
}

func newID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (p *Project) set(status, note string) {
	p.st.Lock()
	p.status, p.note = status, note
	p.st.Unlock()
}

func samePath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

func registerProject(path string) (*Project, error) {
	for _, p := range projects() {
		if samePath(p.Path, path) {
			return p, nil
		}
	}
	p := &Project{ID: newID(), Name: filepath.Base(path), Path: path}
	cfgMu.Lock()
	cfg.Projects = append(cfg.Projects, p)
	saveConfig()
	cfgMu.Unlock()
	return p, nil
}

// addFolder подключает папку с компьютера: при необходимости превращает её в проект с версиями.
func addFolder(path string) (*Project, error) {
	path = filepath.Clean(strings.TrimSpace(path))
	fi, err := os.Stat(path)
	if err != nil || !fi.IsDir() {
		return nil, errors.New("такой папки нет")
	}
	home, _ := os.UserHomeDir()
	if filepath.Dir(path) == path || samePath(path, home) {
		return nil, errors.New("выберите папку конкретного сайта, а не весь диск или всю папку пользователя")
	}
	if top, err := git(path, "rev-parse", "--show-toplevel"); err == nil && !samePath(filepath.FromSlash(top), path) && !isRepo(path) {
		return nil, fmt.Errorf("эта папка — часть другого проекта (%s). Добавьте ту папку целиком", filepath.FromSlash(top))
	}
	if !isRepo(path) {
		if _, err := git(path, "init", "-q", "-b", "main"); err != nil {
			return nil, err
		}
	}
	ensureExcludes(path)
	p, err := registerProject(path)
	if err != nil {
		return nil, err
	}
	go p.sync(true)
	return p, nil
}

func sitesDir() string {
	home, _ := os.UserHomeDir()
	d := filepath.Join(home, "Documents")
	if _, err := os.Stat(d); err != nil {
		d = home
	}
	return filepath.Join(d, "Сайты")
}

func createProject(name string) (*Project, error) {
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsAny(name, `\/:*?"<>|`) {
		return nil, errors.New("введите название без символов \\ / : * ? \" < > |")
	}
	path := filepath.Join(sitesDir(), name)
	if _, err := os.Stat(path); err == nil {
		return nil, errors.New("папка с таким названием уже есть: " + path)
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		return nil, err
	}
	return addFolder(path)
}

func cloneProject(r Repo) (*Project, error) {
	if !strings.HasPrefix(r.CloneURL, "https://"+ghHost+"/") && os.Getenv("SITEHUB_GITHUB_API") == "" {
		return nil, errors.New("неверный адрес проекта")
	}
	path := filepath.Join(sitesDir(), r.Name)
	if _, err := os.Stat(path); err == nil {
		if isRepo(path) && strings.EqualFold(strings.TrimSuffix(hasOrigin(path), ".git"), strings.TrimSuffix(r.CloneURL, ".git")) {
			return addFolder(path)
		}
		return nil, errors.New("папка уже существует: " + path)
	}
	os.MkdirAll(sitesDir(), 0o755)
	if _, err := gitRun(gitOpts{timeout: 15 * time.Minute}, "clone", "-q", "--", r.CloneURL, path); err != nil {
		return nil, errors.New(humanGitError(err))
	}
	return addFolder(path)
}

func removeProject(id string) {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	out := cfg.Projects[:0]
	for _, p := range cfg.Projects {
		if p.ID != id {
			out = append(out, p)
		}
	}
	cfg.Projects = out
	saveConfig()
}

// ensureRemote заводит для проекта закрытое хранилище на GitHub, если его ещё нет.
func (p *Project) ensureRemote() error {
	if u := hasOrigin(p.Path); u != "" {
		p.st.Lock()
		p.remote = u
		p.st.Unlock()
		return nil
	}
	if getAccount() == nil {
		return errors.New("войдите в GitHub, чтобы версии хранились и там")
	}
	r, err := createRepo(repoName(p.Name))
	if err != nil {
		return err
	}
	if _, err := git(p.Path, "remote", "add", "origin", r.CloneURL); err != nil {
		return err
	}
	p.st.Lock()
	p.remote = r.CloneURL
	p.st.Unlock()
	return nil
}

// save записывает версию. message == "" — автоматическое описание.
func (p *Project) save(message string, allowEmpty bool) (bool, error) {
	p.set("saving", "")
	saved, warns, err := commitAll(p.Path, message, identity(), allowEmpty)
	p.st.Lock()
	if len(warns) > 0 {
		p.warning = strings.Join(warns, "; ")
	}
	p.lastFP = ""
	p.st.Unlock()
	if err != nil {
		p.set("error", humanGitError(err))
		return false, err
	}
	p.push()
	return saved, nil
}

func (p *Project) push() {
	p.st.Lock()
	p.head = headSHA(p.Path)
	p.lastPush = time.Now()
	p.st.Unlock()
	if p.head == "" {
		p.set("saved", "Пока пусто — версии появятся, когда в папке будут файлы")
		return
	}
	if err := p.ensureRemote(); err != nil {
		p.set("local", err.Error())
		return
	}
	if !aheadOfRemote(p.Path) {
		p.set("saved", "")
		return
	}
	if err := pushCurrent(p.Path, identity()); err != nil {
		logf("push %s: %v", p.Path, err)
		p.set("local", humanGitError(err))
		return
	}
	p.st.Lock()
	p.head = headSHA(p.Path)
	p.st.Unlock()
	p.set("saved", "")
}

// sync — один проход слежения за папкой.
func (p *Project) sync(force bool) {
	if !p.mu.TryLock() {
		return
	}
	defer p.mu.Unlock()
	if _, err := os.Stat(p.Path); err != nil {
		p.set("missing", "Папка не найдена: "+p.Path)
		return
	}
	if !isRepo(p.Path) {
		p.set("missing", "В папке пропали данные версий (.git)")
		return
	}
	if inSpecialState(p.Path) || currentBranch(p.Path) == "" {
		p.set("paused", "С папкой сейчас работает другая программа — жду, пока закончит")
		return
	}
	ch, err := statusChanges(p.Path)
	if err != nil {
		p.set("error", humanGitError(err))
		return
	}
	now := time.Now()
	if len(ch) > 0 {
		fp := fingerprint(p.Path, ch)
		p.st.Lock()
		changed := fp != p.lastFP
		if changed {
			p.lastFP, p.changedAt = fp, now
		}
		wait := time.Duration(cfg.Settings.QuietSeconds)*time.Second - now.Sub(p.changedAt)
		p.st.Unlock()
		if wait > 0 && !force {
			p.set("pending", fmt.Sprintf("%d", int(wait.Seconds())+1))
			return
		}
		p.save("", false)
		return
	}
	p.st.Lock()
	needPush := force || p.status == "" || p.status == "pending" || p.status == "saving" || p.status == "paused" || p.status == "missing" || p.status == "error" || now.Sub(p.lastPush) > 30*time.Second
	needFetch := now.Sub(p.lastFetch) > 10*time.Minute
	if needFetch {
		p.lastFetch = now
	}
	p.st.Unlock()
	if needFetch && hasOrigin(p.Path) != "" && !aheadOfRemote(p.Path) {
		pullIfBehind(p.Path)
		needPush = true
	}
	if needPush {
		p.push()
	}
}

func watcher() {
	for i := 0; ; i++ {
		if gitPath == "" {
			gitPath = findGit()
		}
		if gitPath != "" {
			if getAccount() == nil && i%30 == 29 {
				login(false) // тихо пробуем войти снова (например, появился интернет)
			}
			for _, p := range projects() {
				p.sync(false)
			}
		}
		time.Sleep(4 * time.Second)
	}
}

func (p *Project) view() map[string]any {
	p.st.Lock()
	defer p.st.Unlock()
	web := strings.TrimSuffix(p.remote, ".git")
	if !strings.HasPrefix(web, "https://") {
		web = ""
	}
	return map[string]any{"id": p.ID, "name": p.Name, "path": p.Path, "status": p.status, "note": p.note, "warning": p.warning, "head": p.head, "web": web}
}
