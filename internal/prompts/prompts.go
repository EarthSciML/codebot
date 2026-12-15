// Package prompts renders codex prompts from built-in templates, which a
// policy's prompts_dir may override file by file.
package prompts

import (
	"bytes"
	"embed"
	"fmt"
	"os"
	"path/filepath"
	"text/template"
)

//go:embed builtin/*.md
var builtin embed.FS

// Render renders the template for a task kind (e.g. "review"). If dir is
// non-empty and contains <kind>.md, that file is used instead of the built-in.
func Render(dir, kind string, data any) (string, error) {
	src, err := Source(dir, kind)
	if err != nil {
		return "", err
	}
	t, err := template.New(kind).Option("missingkey=error").Parse(src)
	if err != nil {
		return "", fmt.Errorf("prompt %s: %w", kind, err)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("prompt %s: %w", kind, err)
	}
	return buf.String(), nil
}

// Source returns the raw template text for a task kind.
func Source(dir, kind string) (string, error) {
	if dir != "" {
		b, err := os.ReadFile(filepath.Join(dir, kind+".md"))
		if err == nil {
			return string(b), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
	}
	b, err := builtin.ReadFile("builtin/" + kind + ".md")
	if err != nil {
		return "", fmt.Errorf("no prompt template for %q", kind)
	}
	return string(b), nil
}
