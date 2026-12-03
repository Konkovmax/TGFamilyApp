// Package web встраивает страницу приложения в бинарник сервера.
package web

import "embed"

//go:embed index.html
var FS embed.FS
