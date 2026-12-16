package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Задаются при сборке: -ldflags "-X main.appVersion=0.2.0 -X main.updateRepo=владелец/репозиторий"
var (
	appVersion = "0.0.0-dev"
	updateRepo = "" // GitHub-репозиторий, в Releases которого лежит SiteHub.exe
)

const exeAsset = "SiteHub.exe"

func newer(a, b string) bool { // a новее b?
	pa, pb := strings.Split(strings.TrimPrefix(a, "v"), "."), strings.Split(strings.TrimPrefix(b, "v"), ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(strings.SplitN(pa[i], "-", 2)[0])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(strings.SplitN(pb[i], "-", 2)[0])
		}
		if x != y {
			return x > y
		}
	}
	return false
}

func ghGet(url, accept string) (*http.Response, error) {
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "SiteHub")
	if a := getAccount(); a != nil && strings.HasPrefix(url, "https://api.github.com/") {
		req.Header.Set("Authorization", "Bearer "+a.token) // нужно, только если репозиторий с обновлениями закрытый
	}
	return (&http.Client{Timeout: 10 * time.Minute}).Do(req)
}

func checkUpdate() {
	if updateRepo == "" || runtime.GOOS != "windows" {
		return
	}
	resp, err := ghGet("https://api.github.com/repos/"+updateRepo+"/releases/latest", "application/vnd.github+json")
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return
	}
	var rel struct {
		Tag    string `json:"tag_name"`
		Assets []struct {
			Name string `json:"name"`
			URL  string `json:"url"`
		} `json:"assets"`
	}
	if json.NewDecoder(resp.Body).Decode(&rel) != nil || !newer(rel.Tag, appVersion) {
		return
	}
	var exeURL, sumURL string
	for _, a := range rel.Assets {
		switch a.Name {
		case exeAsset:
			exeURL = a.URL
		case exeAsset + ".sha256":
			sumURL = a.URL
		}
	}
	if exeURL == "" {
		return
	}
	self, err := os.Executable()
	if err != nil {
		return
	}
	newPath, oldPath := self+".new", self+".old"
	if err := download(exeURL, newPath); err != nil {
		logf("обновление: %v", err)
		return
	}
	if sumURL != "" {
		if r, err := ghGet(sumURL, "application/octet-stream"); err == nil {
			b, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
			r.Body.Close()
			want := strings.ToLower(strings.Fields(string(b) + " x")[0])
			if got := fileSum(newPath); got != want {
				logf("обновление %s: контрольная сумма не сошлась", rel.Tag)
				os.Remove(newPath)
				return
			}
		}
	}
	// Дожидаемся, пока закончатся операции с проектами, и больше их не начинаем.
	for _, p := range projects() {
		p.mu.Lock()
	}
	os.Remove(oldPath)
	if err := os.Rename(self, oldPath); err != nil {
		logf("обновление: %v", err)
		os.Exit(1)
	}
	if err := os.Rename(newPath, self); err != nil {
		os.Rename(oldPath, self)
		logf("обновление: %v", err)
		os.Exit(1)
	}
	logf("обновление %s -> %s", appVersion, rel.Tag)
	exec.Command(self, "--background", "--after-update").Start()
	os.Exit(0)
}

func download(url, dest string) error {
	r, err := ghGet(url, "application/octet-stream")
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return fmt.Errorf("загрузка: код %d", r.StatusCode)
	}
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, r.Body)
	f.Close()
	if err == nil && n < 1<<20 {
		err = fmt.Errorf("файл обновления подозрительно мал")
	}
	if err != nil {
		os.Remove(dest)
	}
	return err
}

func fileSum(p string) string {
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil))
}

func updater() {
	if self, err := os.Executable(); err == nil {
		os.Remove(self + ".old")
		os.Remove(filepath.Clean(self + ".new"))
	}
	time.Sleep(20 * time.Second)
	for {
		checkUpdate()
		time.Sleep(10 * time.Minute)
	}
}
