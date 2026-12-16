package main

import (
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

//go:embed ui/index.html
var indexHTML string

const port = "47821"

var (
	token      string
	installing sync.Mutex
	installMsg string
)

func logf(format string, a ...any) {
	os.MkdirAll(dataDir(), 0o755)
	p := filepath.Join(dataDir(), "log.txt")
	if fi, err := os.Stat(p); err == nil && fi.Size() > 2<<20 {
		os.Rename(p, p+".old")
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s "+format+"\n", append([]any{time.Now().Format("2006-01-02 15:04:05")}, a...)...)
}

func openWindow() {
	url := "http://127.0.0.1:" + port + "/"
	if os.Getenv("SITEHUB_NO_WINDOW") != "" {
		return
	}
	if runtime.GOOS != "windows" {
		exec.Command("xdg-open", url).Start()
		return
	}
	for _, base := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles"), os.Getenv("LocalAppData")} {
		for _, rel := range []string{`Microsoft\Edge\Application\msedge.exe`, `Google\Chrome\Application\chrome.exe`} {
			exe := filepath.Join(base, rel)
			if _, err := os.Stat(exe); base != "" && err == nil {
				if exec.Command(exe, "--app="+url, "--window-size=1180,800").Start() == nil {
					return
				}
			}
		}
	}
	exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
}

func openPath(p string) {
	if runtime.GOOS == "windows" {
		exec.Command("explorer.exe", p).Start()
	} else {
		exec.Command("xdg-open", p).Start()
	}
}

func openURL(u string) {
	if !strings.HasPrefix(u, "https://") {
		return
	}
	if runtime.GOOS == "windows" {
		exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
	} else {
		exec.Command("xdg-open", u).Start()
	}
}

func powershell(script string) (string, error) {
	u := utf16.Encode([]rune(script))
	b := make([]byte, len(u)*2)
	for i, c := range u {
		b[2*i], b[2*i+1] = byte(c), byte(c>>8)
	}
	cmd := exec.Command("powershell.exe", "-NoProfile", "-STA", "-EncodedCommand", base64.StdEncoding.EncodeToString(b))
	hide(cmd)
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func pickFolder() (string, error) {
	if runtime.GOOS != "windows" {
		return "", errors.New("выбор папки работает только в Windows")
	}
	return powershell(`[Console]::OutputEncoding=[Text.Encoding]::UTF8
Add-Type -AssemblyName System.Windows.Forms
$o=New-Object System.Windows.Forms.Form -Property @{TopMost=$true;ShowInTaskbar=$false;Opacity=0}
$o.Show();$o.Activate()
$d=New-Object System.Windows.Forms.FolderBrowserDialog
$d.Description='Выберите папку с сайтом'
$d.ShowNewFolderButton=$true
if($d.ShowDialog($o) -eq 'OK'){$d.SelectedPath}
$o.Close()`)
}

func installGit() {
	if !installing.TryLock() {
		return
	}
	defer installing.Unlock()
	installMsg = "working"
	if runtime.GOOS != "windows" {
		installMsg = "Автоматическая установка работает только в Windows"
		return
	}
	cmd := exec.Command("winget", "install", "--id", "Git.Git", "-e", "--source", "winget", "--silent", "--accept-package-agreements", "--accept-source-agreements")
	hide(cmd)
	out, err := cmd.CombinedOutput()
	gitPath = findGit()
	if gitPath == "" {
		logf("winget: %v %s", err, out)
		installMsg = "Не получилось установить автоматически. Установите вручную по ссылке ниже, на все вопросы установщика нажимайте Next."
		return
	}
	installMsg = ""
}

func setAutostart(on bool) {
	self, _ := os.Executable()
	setAutostartFor(on, self)
}

func setAutostartFor(on bool, self string) {
	if runtime.GOOS != "windows" {
		return
	}
	key := `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`
	var cmd *exec.Cmd
	if on {
		cmd = exec.Command("reg", "add", key, "/v", "SiteHub", "/t", "REG_SZ", "/d", `"`+self+`" --background`, "/f")
	} else {
		cmd = exec.Command("reg", "delete", key, "/v", "SiteHub", "/f")
	}
	hide(cmd)
	cmd.Run()
}

type req struct {
	ID       string    `json:"id"`
	SHA      string    `json:"sha"`
	Path     string    `json:"path"`
	Name     string    `json:"name"`
	Message  string    `json:"message"`
	Repo     Repo      `json:"repo"`
	Settings *Settings `json:"settings"`
}

func reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err != nil {
		w.WriteHeader(400)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	if v == nil {
		v = map[string]bool{"ok": true}
	}
	json.NewEncoder(w).Encode(v)
}

func stateView() map[string]any {
	ps := []map[string]any{}
	for _, p := range projects() {
		ps = append(ps, p.view())
	}
	var acc any
	if a := getAccount(); a != nil {
		acc = map[string]string{"login": a.Login, "name": a.Name}
	}
	cfgMu.Lock()
	s := cfg.Settings
	cfgMu.Unlock()
	return map[string]any{"version": appVersion, "git": gitPath != "", "installMsg": installMsg, "account": acc, "projects": ps, "settings": s, "sitesDir": sitesDir()}
}

func handle(w http.ResponseWriter, r *http.Request) {
	if r.Host != "127.0.0.1:"+port && r.Host != "localhost:"+port {
		http.Error(w, "forbidden", 403)
		return
	}
	if r.URL.Path == "/" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, strings.Replace(indexHTML, "__TOKEN__", token, 1))
		return
	}
	if r.URL.Path == "/favicon.ico" {
		w.WriteHeader(204)
		return
	}
	if r.Header.Get("X-Token") != token {
		http.Error(w, "forbidden", 403)
		return
	}
	var q req
	if r.Method == "POST" {
		json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&q)
	} else {
		q.ID, q.SHA = r.URL.Query().Get("id"), r.URL.Query().Get("sha")
	}
	var p *Project
	if strings.HasPrefix(r.URL.Path, "/api/project/") {
		if p = findProject(q.ID); p == nil {
			reply(w, nil, errors.New("проект не найден"))
			return
		}
		if q.SHA != "" && !validSHA(q.SHA) {
			reply(w, nil, errors.New("неверная версия"))
			return
		}
	}
	switch r.URL.Path {
	case "/api/state":
		reply(w, stateView(), nil)
	case "/api/git/install":
		go installGit()
		reply(w, nil, nil)
	case "/api/git/recheck":
		gitPath = findGit()
		reply(w, nil, nil)
	case "/api/login":
		reply(w, nil, login(true))
	case "/api/pick-folder":
		path, err := pickFolder()
		reply(w, map[string]string{"path": path}, err)
	case "/api/add-folder":
		np, err := addFolder(q.Path)
		replyProject(w, np, err)
	case "/api/create":
		np, err := createProject(q.Name)
		replyProject(w, np, err)
	case "/api/repos":
		rs, err := listRepos()
		reply(w, rs, err)
	case "/api/clone":
		np, err := cloneProject(q.Repo)
		replyProject(w, np, err)
	case "/api/settings":
		if q.Settings != nil && q.Settings.QuietSeconds >= 10 && q.Settings.QuietSeconds <= 3600 {
			cfgMu.Lock()
			changed := cfg.Settings.Autostart != q.Settings.Autostart
			cfg.Settings = *q.Settings
			saveConfig()
			cfgMu.Unlock()
			if changed {
				setAutostart(q.Settings.Autostart)
			}
		}
		reply(w, nil, nil)
	case "/api/quit":
		reply(w, nil, nil)
		go func() { time.Sleep(300 * time.Millisecond); os.Exit(0) }()
	case "/api/project/remove":
		removeProject(p.ID)
		reply(w, nil, nil)
	case "/api/project/versions":
		reply(w, listVersions(p.Path, 500), nil)
	case "/api/project/version":
		ch, err := versionChanges(p.Path, q.SHA)
		reply(w, ch, err)
	case "/api/project/save":
		p.mu.Lock()
		saved, err := p.save(strings.TrimSpace(q.Message), strings.TrimSpace(q.Message) != "")
		p.mu.Unlock()
		reply(w, map[string]bool{"saved": saved}, err)
	case "/api/project/restore":
		p.mu.Lock()
		defer p.mu.Unlock()
		if _, err := p.save("", false); err != nil { // сначала сохраняем то, что есть сейчас
			reply(w, nil, errors.New(humanGitError(err)))
			return
		}
		changed, err := restoreTo(p.Path, q.SHA, q.Message, identity())
		if err != nil {
			p.set("error", humanGitError(err))
			reply(w, nil, errors.New(humanGitError(err)))
			return
		}
		p.push()
		reply(w, map[string]bool{"changed": changed}, nil)
	case "/api/project/open-version":
		dest := filepath.Join(os.TempDir(), "SiteHub", p.Name+" — версия "+q.SHA[:7])
		if err := exportVersion(p.Path, q.SHA, dest); err != nil {
			reply(w, nil, err)
			return
		}
		openPath(dest)
		reply(w, map[string]string{"path": dest}, nil)
	case "/api/project/open-folder":
		openPath(p.Path)
		reply(w, nil, nil)
	case "/api/project/open-web":
		openURL(fmt.Sprint(p.view()["web"]))
		reply(w, nil, nil)
	default:
		http.NotFound(w, r)
	}
}

func replyProject(w http.ResponseWriter, p *Project, err error) {
	if err != nil {
		reply(w, nil, err)
		return
	}
	reply(w, map[string]string{"id": p.ID}, nil)
}

func main() {
	background := false
	afterUpdate := false
	for _, a := range os.Args[1:] {
		background = background || a == "--background"
		afterUpdate = afterUpdate || a == "--after-update"
	}
	if !afterUpdate && !background && selfInstall() {
		return
	}
	var ln net.Listener
	var err error
	for i := 0; i < 20; i++ {
		ln, err = net.Listen("tcp", "127.0.0.1:"+port)
		if err == nil || !afterUpdate {
			break
		}
		time.Sleep(500 * time.Millisecond) // ждём, пока закроется предыдущая версия
	}
	if err != nil { // программа уже запущена — просто показываем её окно
		if !background {
			openWindow()
		}
		return
	}
	b := make([]byte, 16)
	rand.Read(b)
	token = hex.EncodeToString(b)
	if t := os.Getenv("SITEHUB_TOKEN"); t != "" {
		token = t
	}
	loadConfig()
	gitPath = findGit()
	logf("запуск, версия %s", appVersion)
	go func() {
		if gitPath != "" {
			login(false)
		}
		watcher()
	}()
	go updater()
	if !background {
		openWindow()
	}
	http.Serve(ln, http.HandlerFunc(handle))
}

// selfInstall: при запуске скачанного файла программа копирует себя в постоянное место,
// создаёт ярлыки, включает автозапуск и запускается уже оттуда. Возвращает true, если управление передано.
func selfInstall() bool {
	if runtime.GOOS != "windows" || os.Getenv("SITEHUB_PORTABLE") != "" || os.Getenv("LocalAppData") == "" {
		return false
	}
	self, err := os.Executable()
	if err != nil {
		return false
	}
	dir := filepath.Join(os.Getenv("LocalAppData"), "Programs", "SiteHub")
	target := filepath.Join(dir, "SiteHub.exe")
	if samePath(self, target) {
		return false
	}
	_, statErr := os.Stat(target)
	first := statErr != nil
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false
	}
	if data, err := os.ReadFile(self); err == nil {
		tmp := target + ".tmp"
		if os.WriteFile(tmp, data, 0o755) == nil {
			if os.Rename(tmp, target) != nil { // установленная копия сейчас работает — оставляем её
				os.Remove(tmp)
			}
		}
	}
	if _, err := os.Stat(target); err != nil {
		return false // установить не вышло — работаем прямо из скачанного файла
	}
	if first {
		q := strings.ReplaceAll(target, "'", "''")
		powershell(`$s=New-Object -ComObject WScript.Shell
foreach($d in @([Environment]::GetFolderPath('Desktop'),[Environment]::GetFolderPath('Programs'))){$l=$s.CreateShortcut((Join-Path $d 'SiteHub.lnk'));$l.TargetPath='` + q + `';$l.Description='SiteHub — версии ваших сайтов';$l.Save()}`)
		setAutostartFor(true, target)
	}
	return exec.Command(target).Start() == nil
}
