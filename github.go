package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type Account struct {
	Login string `json:"login"`
	Name  string `json:"name"`
	ID    int64  `json:"id"`
	token string
}

var (
	accMu   sync.Mutex
	account *Account
	apiBase = "https://api.github.com"
	ghHost  = "github.com"
)

func init() {
	if v := os.Getenv("SITEHUB_GITHUB_API"); v != "" {
		apiBase = v
	}
}

func getAccount() *Account {
	accMu.Lock()
	defer accMu.Unlock()
	return account
}

// identity — от чьего имени записываются версии.
func identity() []string {
	a := getAccount()
	if a == nil {
		return []string{"-c", "user.name=SiteHub", "-c", "user.email=sitehub@localhost"}
	}
	name := a.Name
	if name == "" {
		name = a.Login
	}
	return []string{"-c", "user.name=" + name, "-c", fmt.Sprintf("user.email=%d+%s@users.noreply.github.com", a.ID, a.Login)}
}

const credQuery = "protocol=https\nhost=github.com\n\n"

func credentialToken(interactive bool) (string, string, error) {
	if t := os.Getenv("SITEHUB_TEST_TOKEN"); t != "" {
		return "test", t, nil
	}
	o := gitOpts{stdin: credQuery, timeout: 5 * time.Minute}
	if !interactive {
		o.env = []string{"GCM_INTERACTIVE=never"}
		o.timeout = 20 * time.Second
	}
	out, err := gitRun(o, "credential", "fill")
	if err != nil {
		return "", "", err
	}
	var user, pass string
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimRight(l, "\r")
		if v, ok := strings.CutPrefix(l, "username="); ok {
			user = v
		}
		if v, ok := strings.CutPrefix(l, "password="); ok {
			pass = v
		}
	}
	if pass == "" {
		return "", "", errors.New("вход не выполнен")
	}
	return user, pass, nil
}

func api(token, method, path string, body any, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, apiBase+path, rd)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "SiteHub")
	cl := &http.Client{Timeout: 30 * time.Second}
	resp, err := cl.Do(req)
	if err != nil {
		return 0, errors.New("нет связи с GitHub (проверьте интернет)")
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("GitHub ответил ошибкой %d: %.200s", resp.StatusCode, data)
	}
	if out != nil {
		json.Unmarshal(data, out)
	}
	return resp.StatusCode, nil
}

func login(interactive bool) error {
	user, token, err := credentialToken(interactive)
	if err != nil {
		return errors.New("не получилось войти в GitHub: " + err.Error())
	}
	var a Account
	code, err := api(token, "GET", "/user", nil, &a)
	if code == 401 {
		gitRun(gitOpts{stdin: "protocol=https\nhost=github.com\nusername=" + user + "\npassword=" + token + "\n\n"}, "credential", "reject")
		return errors.New("GitHub не принял вход, попробуйте ещё раз")
	}
	if err != nil {
		return err
	}
	if os.Getenv("SITEHUB_TEST_TOKEN") == "" {
		gitRun(gitOpts{stdin: "protocol=https\nhost=github.com\nusername=" + user + "\npassword=" + token + "\n\n"}, "credential", "approve")
	}
	a.token = token
	accMu.Lock()
	account = &a
	accMu.Unlock()
	for _, p := range projects() { // сразу отправляем то, что ждало входа
		p.st.Lock()
		p.lastPush = time.Time{}
		p.st.Unlock()
	}
	return nil
}

type Repo struct {
	Name     string `json:"name"`
	FullName string `json:"full_name"`
	CloneURL string `json:"clone_url"`
	HTMLURL  string `json:"html_url"`
	Private  bool   `json:"private"`
	Updated  string `json:"pushed_at"`
}

func listRepos() ([]Repo, error) {
	a := getAccount()
	if a == nil {
		return nil, errors.New("сначала войдите в GitHub")
	}
	all := []Repo{}
	for page := 1; page <= 5; page++ {
		var rs []Repo
		if _, err := api(a.token, "GET", fmt.Sprintf("/user/repos?per_page=100&sort=pushed&affiliation=owner&page=%d", page), nil, &rs); err != nil {
			return nil, err
		}
		all = append(all, rs...)
		if len(rs) < 100 {
			break
		}
	}
	return all, nil
}

func createRepo(name string) (*Repo, error) {
	a := getAccount()
	if a == nil {
		return nil, errors.New("сначала войдите в GitHub")
	}
	for i := 1; i <= 6; i++ {
		n := name
		if i > 1 {
			n = fmt.Sprintf("%s-%d", name, i)
		}
		var r Repo
		code, err := api(a.token, "POST", "/user/repos", map[string]any{"name": n, "private": true, "description": "Сайт. Версии сохраняются автоматически."}, &r)
		if err == nil {
			return &r, nil
		}
		if code != 422 {
			return nil, err
		}
	}
	return nil, errors.New("не удалось подобрать свободное имя проекта на GitHub")
}

var translit = map[rune]string{'а': "a", 'б': "b", 'в': "v", 'г': "g", 'д': "d", 'е': "e", 'ё': "e", 'ж': "zh", 'з': "z", 'и': "i", 'й': "y", 'к': "k", 'л': "l", 'м': "m", 'н': "n", 'о': "o", 'п': "p", 'р': "r", 'с': "s", 'т': "t", 'у': "u", 'ф': "f", 'х': "h", 'ц': "ts", 'ч': "ch", 'ш': "sh", 'щ': "sch", 'ъ': "", 'ы': "y", 'ь': "", 'э': "e", 'ю': "yu", 'я': "ya", 'і': "i", 'ў': "u"}

func repoName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_':
			b.WriteRune(r)
		case translit[r] != "" || r == 'ъ' || r == 'ь':
			b.WriteString(translit[r])
		default:
			b.WriteByte('-')
		}
	}
	n := strings.Trim(b.String(), "-.")
	for strings.Contains(n, "--") {
		n = strings.ReplaceAll(n, "--", "-")
	}
	if n == "" {
		n = "site"
	}
	return n
}
