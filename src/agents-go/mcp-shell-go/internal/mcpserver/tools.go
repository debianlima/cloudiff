package mcpserver

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"cloudiff.local/agents/mcp-shell-go/internal/httpx"
	"cloudiff.local/agents/mcp-shell-go/internal/pyutil"
)

type propSchema struct {
	Type      string `json:"type"`
	MinLength int    `json:"minLength"`
}

type inputSchema struct {
	Type                 string                `json:"type"`
	Properties           map[string]propSchema `json:"properties"`
	Required             []string              `json:"required"`
	AdditionalProperties bool                  `json:"additionalProperties"`
}

type toolDef struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	InputSchema inputSchema `json:"inputSchema"`
}

func stringProp() map[string]propSchema {
	return map[string]propSchema{"path": {Type: "string", MinLength: 1}}
}

// allTools mirrors server.TOOLS (same order, names, descriptions and schemas).
func allTools() []toolDef {
	return []toolDef{
		{
			Name:        "run_shell",
			Description: "Executa um comando com /bin/bash -lc como root no DC (requer política mcp-shell-root).",
			InputSchema: inputSchema{
				Type:                 "object",
				Properties:           map[string]propSchema{"command": {Type: "string", MinLength: 1}},
				Required:             []string{"command"},
				AdditionalProperties: false,
			},
		},
		{
			Name:        "list_files",
			Description: "Lista um diretório do DC (somente leitura).",
			InputSchema: inputSchema{
				Type:                 "object",
				Properties:           stringProp(),
				Required:             []string{"path"},
				AdditionalProperties: false,
			},
		},
		{
			Name:        "read_file",
			Description: "Lê um arquivo de texto do DC (somente leitura, limite de 64 KiB).",
			InputSchema: inputSchema{
				Type:                 "object",
				Properties:           stringProp(),
				Required:             []string{"path"},
				AdditionalProperties: false,
			},
		},
	}
}

func argString(args map[string]any, key, def string) string {
	v, ok := args[key]
	if !ok {
		return def
	}
	return pyutil.String(v)
}

// commandResult is the run_shell payload; field order mirrors the Python dict
// (exit_code, timed_out, duration_ms, output).
type commandResult struct {
	ExitCode   int    `json:"exit_code"`
	TimedOut   bool   `json:"timed_out"`
	DurationMs int    `json:"duration_ms"`
	Output     string `json:"output"`
}

// toolOutcome mirrors the two shapes server.tool_call returned: {"isError",
// "text"} for list_files/read_file/errors, and the bare run_command dict for
// run_shell (no "text" key, so the server JSON-encodes it as the text).
type toolOutcome struct {
	IsError bool
	Text    string
	HasText bool
	Result  any
}

func errorOutcome(msg string) toolOutcome {
	return toolOutcome{IsError: true, Text: msg, HasText: true}
}

func textOutcome(text string) toolOutcome {
	return toolOutcome{IsError: false, Text: text, HasText: true}
}

// toolCall mirrors server.tool_call.
func (s *Server) toolCall(name string, args map[string]any, policies []string, meta map[string]any) toolOutcome {
	if meta == nil {
		meta = map[string]any{}
	}
	allowed := s.Cfg.StrList("access_groups")
	if len(allowed) > 0 {
		allowedSet := map[string]struct{}{}
		for _, a := range allowed {
			allowedSet[a] = struct{}{}
		}
		var have []string
		switch g := meta["groups"].(type) {
		case []any:
			for _, e := range g {
				have = append(have, pyutil.String(e))
			}
		case []string:
			have = append(have, g...)
		case string:
			if g != "" {
				have = append(have, g)
			}
		}
		idents := make([]string, 0, 3)
		for _, k := range []string{"sub", "email", "preferred_username"} {
			id := ""
			if v := meta[k]; pyutil.Truthy(v) {
				id = pyutil.String(v)
			}
			idents = append(idents, strings.ToLower(strings.TrimSpace(id)))
		}
		rootUsers := map[string]struct{}{}
		for _, x := range s.Cfg.StrList("root_users") {
			rootUsers[strings.ToLower(strings.TrimSpace(x))] = struct{}{}
		}
		allowedHit := false
		for _, h := range have {
			if _, ok := allowedSet[h]; ok {
				allowedHit = true
				break
			}
		}
		rootHit := false
		for _, id := range idents {
			if _, ok := rootUsers[id]; ok {
				rootHit = true
				break
			}
		}
		if !allowedHit && !rootHit {
			return errorOutcome("group required: " + strings.Join(pyutil.SortedUnique(allowed), ","))
		}
	}

	switch name {
	case "run_shell":
		if !pyutil.ContainsString(policies, s.Cfg.StrGet("root_policy", "mcp-shell-root")) {
			return errorOutcome("root policy required")
		}
		cr := s.runCommand(
			argString(args, "command", ""),
			s.Cfg.IntGet("timeout", 120),
			s.Cfg.IntGet("max_output", 65536),
		)
		return toolOutcome{Result: cr}
	case "list_files":
		path := argString(args, "path", "/")
		entries, err := listDir(path)
		if err != nil {
			return errorOutcome("list_files: " + err.Error())
		}
		if len(entries) > 500 {
			entries = entries[:500]
		}
		payload := struct {
			Path    string   `json:"path"`
			Entries []string `json:"entries"`
		}{Path: path, Entries: entries}
		return textOutcome(string(httpx.Marshal(payload)))
	case "read_file":
		path := argString(args, "path", "")
		text, err := readFileText(path, 65536)
		if err != nil {
			return errorOutcome("read_file: " + err.Error())
		}
		return textOutcome(text)
	default:
		return errorOutcome("unknown tool: " + name)
	}
}

func listDir(path string) ([]string, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, nil
}

func readFileText(path string, limit int) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	buf := make([]byte, limit)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", err
	}
	return decodeUTF8Replace(buf[:n]), nil
}

// decodeUTF8Replace mirrors bytes.decode("utf-8", "replace"): each invalid
// byte becomes U+FFFD.
func decodeUTF8Replace(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	sb.Grow(len(b))
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		if r == utf8.RuneError && size == 1 {
			sb.WriteRune(utf8.RuneError)
			b = b[1:]
			continue
		}
		sb.Write(b[:size])
		b = b[size:]
	}
	return sb.String()
}

// runCommand mirrors run_command: shell -lc, merged stdout/stderr, timeout =>
// exit 124 + timed_out, output truncated by characters with "\n...[truncado]".
func (s *Server) runCommand(command string, timeout, maxOutput int) commandResult {
	started := s.now()
	shell := s.Cfg.StrGet("shell", "/bin/bash")
	var env []string
	var cwd string
	if runtime.GOOS != "windows" {
		env = []string{
			"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
			"HOME=/root",
		}
		cwd = s.Cfg.StrGet("workdir", "/root")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "-lc", command)
	cmd.Env = env
	cmd.Dir = cwd
	cmd.WaitDelay = 2 * time.Second
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf

	err := cmd.Run()
	timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			// Shell could not be started (Python would have raised): surface
			// it as a diagnostic result rather than dropping the connection.
			code = 127
			if buf.Len() == 0 {
				buf.WriteString(err.Error())
			}
		}
	}
	if timedOut {
		code = 124
	}
	out := buf.String()
	if utf8.RuneCountInString(out) > maxOutput {
		out = pyutil.Trunc(out, maxOutput) + "\n...[truncado]"
	}
	return commandResult{
		ExitCode:   code,
		TimedOut:   timedOut,
		DurationMs: int(s.now().Sub(started).Milliseconds()),
		Output:     out,
	}
}
