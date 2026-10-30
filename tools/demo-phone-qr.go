//go:build ignore

// demo-phone-qr writes the demo server's public pairing code into its page, as
// an inline SVG and as text, between the page's demo-phone-qr markers
// (implementation notes (not distributed)). The code carries no secret and
// changes only with the server's host key:
//
//	go run tools/demo-phone-qr.go "<ssh-ed25519 AAAA...>"
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/skip2/go-qrcode"
)

const (
	pagePath = "packaging/demo-server/www/index.html"
	address  = "demo.filees.space:22"
)

func replaceBetween(page, name, content string) (string, error) {
	start, end := "<!--"+name+"-->", "<!--/"+name+"-->"
	from := strings.Index(page, start)
	to := strings.Index(page, end)
	if from < 0 || to < from {
		return "", fmt.Errorf("markers %s are missing", name)
	}
	return page[:from+len(start)] + content + page[to:], nil
}

func svg(content string) (string, error) {
	code, err := qrcode.New(content, qrcode.Medium)
	if err != nil {
		return "", err
	}
	bitmap := code.Bitmap()
	var path strings.Builder
	for y, row := range bitmap {
		for x, dark := range row {
			if dark {
				fmt.Fprintf(&path, "M%d %dh1v1h-1z", x, y)
			}
		}
	}
	return fmt.Sprintf(`<svg class="qr" viewBox="0 0 %[1]d %[1]d" xmlns="http://www.w3.org/2000/svg" role="img" aria-label="QR" shape-rendering="crispEdges"><rect width="%[1]d" height="%[1]d" fill="#fff"/><path d="%[2]s" fill="#000"/></svg>`, len(bitmap), path.String()), nil
}

func run() error {
	if len(os.Args) != 2 || len(strings.Fields(os.Args[1])) != 2 {
		return fmt.Errorf(`usage: go run tools/demo-phone-qr.go "<ssh-ed25519 AAAA...>" (the key without its comment)`)
	}
	payload, err := json.Marshal(struct {
		Address       string `json:"address"`
		HostPublicKey string `json:"host_public_key"`
		Demo          bool   `json:"demo"`
	}{address, os.Args[1], true})
	if err != nil {
		return err
	}
	image, err := svg(string(payload))
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(pagePath)
	if err != nil {
		return err
	}
	page, err := replaceBetween(string(raw), "demo-phone-qr", image)
	if err != nil {
		return err
	}
	// Outside the textarea: anything inside it, a comment too, is what gets copied.
	code := `<textarea class="qr-text" readonly rows="4" aria-label="Pairing code">` + strings.ReplaceAll(string(payload), `"`, "&quot;") + `</textarea>`
	if page, err = replaceBetween(page, "demo-phone-code", code); err != nil {
		return err
	}
	return os.WriteFile(pagePath, []byte(page), 0o644)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "demo-phone-qr:", err)
		os.Exit(1)
	}
}
