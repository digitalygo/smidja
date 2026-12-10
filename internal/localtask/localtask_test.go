package localtask

import (
	"strings"
	"testing"
)

func TestValidateCommands(t *testing.T) {
	valid := map[string]Command{
		"go-test": {Argv: []string{"go", "test", "./..."}, TimeoutSeconds: 300},
		"hello":   {Script: "printf 'hello\\n'"},
		"subset":  {Argv: []string{"/usr/local/go/bin/go", "vet", "./..."}, Paths: []string{"pkg/main.go", "note.txt"}},
	}
	if err := ValidateCommands(valid); err != nil {
		t.Fatalf("valid commands rejected: %v", err)
	}
	cases := []map[string]Command{
		nil,
		{},
		{"Bad Name": {Script: "true"}},
		{"UPPER": {Script: "true"}},
		{"-lead": {Script: "true"}},
		{"ok": {}},
		{"ok": {Argv: []string{"true"}, Script: "true"}},
		{"ok": {Argv: []string{}}},
		{"ok": {Script: "  "}},
		{"ok": {Argv: []string{""}}},
		{"ok": {Argv: []string{"a b", "x"}}},
		{"ok": {Argv: []string{"true"}, TimeoutSeconds: 601}},
		{"ok": {Argv: []string{"true"}, TimeoutSeconds: -1}},
		{"ok": {Script: strings.Repeat("x", 16385)}},
		{"ok": {Argv: []string{"true"}, Paths: []string{"../escape"}}},
		{"ok": {Argv: []string{"true"}, Paths: []string{"."}}},
		{"ok": {Argv: []string{"true"}, Paths: []string{"dir/./file"}}},
		{"ok": {Argv: []string{"true"}, Paths: []string{strings.Repeat("dir/", 32) + "file"}}},
		{"ok": {Argv: []string{"true"}, Paths: []string{"/abs/path"}}},
		{"ok": {Argv: []string{"true"}, Paths: []string{".env"}}},
		{"ok": {Argv: []string{"true"}, Paths: []string{".git/config"}}},
		{"ok": {Argv: []string{"true"}, Paths: []string{"certs/key.pem"}}},
		{"ok": {Argv: []string{"true"}, Paths: []string{"a//b"}}},
		{"ok": {Argv: []string{"true"}, Paths: []string{"a", "a"}}},
		{"ok": {Argv: []string{"true"}, Paths: []string{"dir/id_rsa"}}},
	}
	for index, commands := range cases {
		if err := ValidateCommands(commands); err == nil {
			t.Fatalf("case %d accepted: %+v", index, commands)
		}
	}
}

func TestCommandDisplay(t *testing.T) {
	argv := Command{Argv: []string{"go", "test", "./...", "a b", "it's"}}
	want := "go test ./... 'a b' 'it'\\''s'"
	if got := argv.Display(); got != want {
		t.Fatalf("display = %q want %q", got, want)
	}
	script := Command{Script: "  printf hi\n"}
	if got := script.Display(); got != "  printf hi\n" {
		t.Fatalf("script display = %q", got)
	}
}

func TestSanitizeOutput(t *testing.T) {
	input := []byte("\x1b[31mred\x1b[0m plain\ttext\r\nkeep\x00drop\x07bell\xff-end\u009b\u202e")
	got := sanitizeOutput(input, 4096)
	if strings.Contains(got, "\x1b") || strings.ContainsRune(got, '\x00') || strings.ContainsRune(got, '\a') || strings.ContainsRune(got, '\r') || strings.ContainsRune(got, '\u009b') || strings.ContainsRune(got, '\u202e') {
		t.Fatalf("unsanitized output %q", got)
	}
	if !strings.Contains(got, "red plain\ttext\nkeepdropbell") {
		t.Fatalf("output = %q", got)
	}
	osc := sanitizeOutput([]byte("a\x1b]0;title\ab"), 4096)
	if osc != "ab" {
		t.Fatalf("osc output = %q", osc)
	}
	bounded := sanitizeOutput([]byte(strings.Repeat("é", 100)), 10)
	if len(bounded) > 10 {
		t.Fatalf("bounded len = %d", len(bounded))
	}
}
