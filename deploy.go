package main

// Задел под публикацию сайтов (деплой).
//
// Чтобы добавить способ публикации, нужно реализовать Deployer и
// зарегистрировать его в deployers. Проект хранит выбранный способ и его
// настройки в Project.Deploy; публиковать можно любую версию по её sha —
// файлы версии достаются функцией exportVersion (см. git.go).
type Deployer interface {
	ID() string    // "github-pages", "netlify", "ftp" …
	Title() string // название для интерфейса
	Deploy(p *Project, sha string, dir string) (url string, err error)
}

type DeployConfig struct {
	Provider string            `json:"provider,omitempty"`
	Options  map[string]string `json:"options,omitempty"`
	LastSHA  string            `json:"lastSha,omitempty"`
	LastURL  string            `json:"lastUrl,omitempty"`
}

var deployers = map[string]Deployer{}
