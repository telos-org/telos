package executor

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/telos-org/telos/internal/platform"
	"github.com/telos-org/telos/internal/sessionapi"
)

// Run two Pi processes at once to check that model and tool requests stay
// separate when Pi connects directly over HTTPS and WebSockets.
func TestPiConnectionsRouteModelsAndToolsSeparately(t *testing.T) {
	binary := os.Getenv("TELOS_TEST_PI_BINARY")
	if binary == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("CI must provide TELOS_TEST_PI_BINARY for native Pi routing tests")
		}
		t.Skip("set TELOS_TEST_PI_BINARY to exercise native Pi HTTP transport")
	}
	for _, api := range []string{"openai-completions", "openai-responses", "anthropic-messages", "openai-codex-responses"} {
		t.Run(api, func(t *testing.T) { testPiConnectionTransport(t, binary, api) })
	}
}

func TestLegacyPiFailsTurnWithInferenceConnection(t *testing.T) {
	binary := os.Getenv("TELOS_TEST_LEGACY_PI_BINARY")
	if binary == "" {
		if os.Getenv("CI") == "true" {
			t.Fatal("required integration test binary is missing: TELOS_TEST_LEGACY_PI_BINARY")
		}
		t.Skip("set TELOS_TEST_LEGACY_PI_BINARY to run legacy Pi")
	}
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nexec '" + binary + "' --offline --no-extensions --no-skills --no-prompt-templates --no-themes --no-context-files \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "pi"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	p := platform.NewLocalPlatform(t.TempDir())
	p.Env = map[string]string{"HOME": home, "PI_CODING_AGENT_DIR": home, "PI_TELEMETRY": "0"}
	e := NewPiExecutor(p, "openai/probe", "off", 15)
	e.ModelDefinition = json.RawMessage(`{"id":"probe","name":"Probe","api":"openai-responses","reasoning":false,"input":["text"],"contextWindow":128000,"maxTokens":4096,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0}}`)
	e.Connection = &sessionapi.InferenceConnection{ID: "profile", Provider: "openai", BaseURL: "https://models.test/v1", APIKey: "telos-proxy-" + strings.Repeat("a", 43)}
	result := e.ExecuteTurn("Report success.", "prover", nil)
	if !strings.Contains(result.Error, "inference connections require the compiled Pi 1.0.4") {
		t.Fatalf("legacy Pi did not fail the turn clearly: %+v", result)
	}
}

func testPiConnectionTransport(t *testing.T, binary, api string) {
	provider, path := "telos-bifrost", "/v1/chat/completions"
	basePath := "/v1"
	switch api {
	case "openai-responses":
		provider, path = "openai", "/v1/responses"
	case "anthropic-messages":
		provider, path = "anthropic", "/v1/messages"
		basePath = ""
	case "openai-codex-responses":
		provider, path = "openai-codex", "/v1/codex/responses"
	}
	root := t.TempDir()
	var toolRequests atomic.Int32
	tools := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/check" || r.Header.Get("Authorization") != "" || r.Header.Get("x-api-key") != "" || r.Header.Get("x-bf-vk") != "" {
			t.Error("model request or credentials reached the tool endpoint")
		}
		toolRequests.Add(1)
		io.WriteString(w, "general-tool-output")
	}))
	defer tools.Close()
	type invocation struct {
		command   *exec.Cmd
		output    bytes.Buffer
		calls     atomic.Int32
		key       string
		profileID string
		modelID   string
	}
	runs := make([]*invocation, 0, 2)
	for i := 0; i < 2; i++ {
		run := &invocation{key: "telos-proxy-" + strings.Repeat(string(rune('a'+i)), 43), profileID: fmt.Sprintf("profile-%d", i), modelID: "probe"}
		if api == "openai-codex-responses" {
			claims := base64.RawURLEncoding.EncodeToString([]byte(`{"https://api.openai.com/auth":{"chatgpt_account_id":"telos-proxy"}}`))
			run.key = "telos-proxy." + claims + "." + strings.Repeat(string(rune('a'+i)), 43)
		}
		if i == 1 {
			run.modelID = "configured-child-model"
		}
		checkHeaders := func(r *http.Request) {
			if r.URL.Path != path {
				t.Errorf("unexpected model request: %s%s", r.Host, r.URL.Path)
			}
			if api == "anthropic-messages" {
				if r.Header.Get("x-api-key") != run.key {
					t.Error("Anthropic request used the wrong account credential")
				}
			} else if r.Header.Get("Authorization") != "Bearer "+run.key {
				t.Error("model request used the wrong account credential")
			}
			if provider == "telos-bifrost" && r.Header.Get("x-bf-vk") != run.key {
				t.Error("managed request used the wrong virtual key")
			}
			if api == "openai-codex-responses" && r.Header.Get("chatgpt-account-id") != "telos-proxy" {
				t.Error("Codex request used the wrong account ID")
			}
			for name, values := range r.Header {
				for _, value := range values {
					if strings.Contains(value, "stale-") {
						t.Errorf("old connection header reached new account: %s", name)
					}
				}
			}
		}
		checkBody := func(body []byte) int32 {
			var payload map[string]any
			if err := json.Unmarshal(body, &payload); err != nil || payload["model"] != run.modelID {
				t.Errorf("selected model metadata lost: %s, %v", body, err)
			}
			if api == "openai-completions" && run.modelID == "configured-child-model" && payload["max_tokens"] != float64(3072) {
				t.Errorf("configured model override lost: %s", body)
			}
			call := run.calls.Add(1)
			if call > 1 && !bytes.Contains(body, []byte("general-tool-output")) {
				t.Error("model follow-up lost the tool result")
			}
			return call
		}
		models := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			checkHeaders(r)
			if api != "openai-codex-responses" {
				body, _ := io.ReadAll(r.Body)
				call := checkBody(body)
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, piConnectionStream(api, run.modelID, call == 1))
				return
			}
			if r.Method != http.MethodGet || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
				t.Error("Codex must use its WebSocket transport")
				return
			}
			connection, buffered, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer connection.Close()
			_ = connection.SetDeadline(time.Now().Add(15 * time.Second))
			accept := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
			_, _ = fmt.Fprintf(connection, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(accept[:]))
			for {
				opcode, body, err := piConnectionReadFrame(buffered.Reader)
				if err != nil || opcode == 8 {
					return
				}
				if opcode == 9 {
					_ = piConnectionWriteFrame(connection, 10, body)
					continue
				}
				if opcode != 1 {
					t.Errorf("unexpected WebSocket opcode %d", opcode)
					return
				}
				call := checkBody(body)
				for _, event := range piConnectionResponseEvents(call == 1) {
					data, _ := json.Marshal(event)
					if err := piConnectionWriteFrame(connection, 1, data); err != nil {
						t.Error(err)
						return
					}
				}
			}
		}))
		defer models.Close()
		dir := filepath.Join(root, run.profileID)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		write := func(name string, data []byte) string {
			t.Helper()
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			return path
		}
		transport := "sse"
		if api == "openai-codex-responses" {
			transport = "websocket"
		}
		write("settings.json", []byte(fmt.Sprintf(`{"compaction":{"enabled":false},"retry":{"enabled":false},"transport":%q}`, transport)))
		extension := write("startup.js", piStartupExtension)
		definition := json.RawMessage(fmt.Sprintf(`{"id":%q,"name":"Probe","api":%q,"reasoning":false,"input":["text"],"contextWindow":128000,"maxTokens":4096,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0}}`, run.modelID, api))
		var configured map[string]any
		if err := json.Unmarshal(definition, &configured); err != nil {
			t.Fatal(err)
		}
		// Provider, model, and model-override headers all survive Pi's provider
		// composition. None may override a different connection's credentials.
		staleHeaders := func(level string) map[string]string {
			return map[string]string{"Authorization": "Bearer stale-" + level, "x-api-key": "stale-" + level, "chatgpt-account-id": "stale-" + level, "OpenAI-Organization": "stale-" + level, "x-bf-vk": "stale-" + level}
		}
		configured["baseUrl"] = "https://old-model.test/v1"
		configured["headers"] = staleHeaders("model")
		override := map[string]any{"headers": staleHeaders("override")}
		if i == 1 {
			// An explicitly selected child model inherits the connection but
			// obtains its definition and overrides from the configured registry.
			definition = nil
			override["maxTokens"] = 3072
			if api == "openai-completions" {
				override["compat"] = map[string]string{"maxTokensField": "max_tokens"}
			}
		}
		modelsData, _ := json.Marshal(map[string]any{"providers": map[string]any{provider: map[string]any{
			"baseUrl": "https://old.test/v1", "api": api, "apiKey": "stale-key", "headers": staleHeaders("provider"),
			"models": []any{configured}, "modelOverrides": map[string]any{run.modelID: override},
		}}})
		write("models.json", modelsData)
		config := piStartupConfig{Model: provider + "/" + run.modelID, Definition: definition,
			Connection: &sessionapi.InferenceConnection{ID: run.profileID, Provider: provider, BaseURL: models.URL + basePath, APIKey: run.key, AuthHeader: i == 1 && api != "anthropic-messages"}}
		data, _ := json.Marshal(config)
		configPath := write("startup.json", data)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		run.command = exec.CommandContext(ctx, binary, "--offline", "--no-extensions", "--no-skills", "--no-prompt-templates", "--no-themes", "--no-context-files", "--tools", "bash", "-e", extension, "--model", config.Model, "--thinking", "off", "--mode", "text", "--print", "Run the tool, then report success.")
		var ca bytes.Buffer
		for _, server := range []*httptest.Server{models, tools} {
			if err := pem.Encode(&ca, &pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}); err != nil {
				t.Fatal(err)
			}
		}
		caPath := write("ca.pem", ca.Bytes())
		run.command.Env = append(os.Environ(), "HOME="+dir, "PI_CODING_AGENT_DIR="+dir, "PI_TELEMETRY=0", "TELOS_PI_STARTUP_CONFIG="+configPath,
			"OPENAI_ORG_ID=stale-sdk-org", "OPENAI_PROJECT_ID=stale-sdk-project", "PI_TEST_TOOL_URL="+tools.URL+"/check",
			"HTTP_PROXY=", "HTTPS_PROXY=", "http_proxy=", "https_proxy=", "OPENCLAW_PROXY_URL=",
			"ALL_PROXY=", "all_proxy=", "NO_PROXY=", "no_proxy=", "NODE_EXTRA_CA_CERTS="+caPath, "SSL_CERT_FILE="+caPath, "CURL_CA_BUNDLE="+caPath)
		if i == 0 && api == "openai-responses" {
			bad := exec.CommandContext(ctx, binary, run.command.Args[1:]...)
			bad.Env = append(run.command.Environ(), "HTTPS_PROXY="+tools.URL)
			if out, err := bad.CombinedOutput(); err == nil || !bytes.Contains(out, []byte("transparent inference requires a proxy-free environment")) {
				t.Fatalf("Pi accepted ambient tool proxy: %v\n%s", err, out)
			}
		}
		run.command.Stdout, run.command.Stderr = &run.output, &run.output
		if err := run.command.Start(); err != nil {
			t.Fatal(err)
		}
		defer run.command.Process.Kill()
		runs = append(runs, run)
	}
	for _, run := range runs {
		if err := run.command.Wait(); err != nil || !strings.Contains(run.output.String(), "<status>CONCEDE</status>") {
			t.Fatalf("Pi routing failed: %v\n%s", err, run.output.String())
		}
		if run.calls.Load() != 2 {
			t.Fatalf("model requests = %d, want 2", run.calls.Load())
		}
	}
	if toolRequests.Load() != 2 {
		t.Fatalf("tool requests = %d, want 2", toolRequests.Load())
	}
}

func piConnectionCompletion(delta map[string]any, finish string) string {
	chunk := map[string]any{"id": "completion", "object": "chat.completion.chunk", "created": 1, "model": "probe", "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": nil}}}
	data, _ := json.Marshal(chunk)
	chunk["choices"] = []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}}
	done, _ := json.Marshal(chunk)
	return "data: " + string(data) + "\n\ndata: " + string(done) + "\n\ndata: [DONE]\n\n"
}

const piConnectionToolArguments = `{"command":"test \"$OPENAI_ORG_ID\" = stale-sdk-org && test \"$OPENAI_PROJECT_ID\" = stale-sdk-project && curl --fail --silent \"$PI_TEST_TOOL_URL\""}`
const piConnectionFinalText = "Complete.\n<status>CONCEDE</status>"

func piConnectionResponseEvents(tool bool) []map[string]any {
	item := map[string]any{"type": "message", "id": "msg_final", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": piConnectionFinalText, "annotations": []any{}}}}
	id := "resp_final"
	if tool {
		id = "resp_tool"
		item = map[string]any{"type": "function_call", "id": "fc_tool", "call_id": "call_tool", "name": "bash", "arguments": piConnectionToolArguments, "status": "completed"}
	}
	response := map[string]any{"id": id, "status": "completed", "output": []any{item}, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}
	events := []map[string]any{
		{"type": "response.created", "response": map[string]any{"id": id}},
		{"type": "response.output_item.added", "output_index": 0, "item": item},
	}
	if !tool {
		events = append(events, map[string]any{"type": "response.output_text.delta", "output_index": 0, "content_index": 0, "delta": piConnectionFinalText})
	}
	return append(events,
		map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item},
		map[string]any{"type": "response.completed", "response": response},
	)
}

func piConnectionStream(api, model string, tool bool) string {
	if api == "openai-completions" {
		if tool {
			return piConnectionCompletion(map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0, "id": "call_tool", "type": "function", "function": map[string]any{"name": "bash", "arguments": piConnectionToolArguments}}}}, "tool_calls")
		}
		return piConnectionCompletion(map[string]any{"role": "assistant", "content": piConnectionFinalText}, "stop")
	}
	events := piConnectionResponseEvents(tool)
	if api == "anthropic-messages" {
		block := map[string]any{"type": "text", "text": ""}
		delta := map[string]any{"type": "text_delta", "text": piConnectionFinalText}
		reason := "end_turn"
		if tool {
			block = map[string]any{"type": "tool_use", "id": "call_tool", "name": "bash", "input": map[string]any{}}
			delta = map[string]any{"type": "input_json_delta", "partial_json": piConnectionToolArguments}
			reason = "tool_use"
		}
		events = []map[string]any{
			{"type": "message_start", "message": map[string]any{"id": "msg_probe", "type": "message", "role": "assistant", "model": model, "content": []any{}, "usage": map[string]int{"input_tokens": 1, "output_tokens": 0}}},
			{"type": "content_block_start", "index": 0, "content_block": block},
			{"type": "content_block_delta", "index": 0, "delta": delta},
			{"type": "content_block_stop", "index": 0},
			{"type": "message_delta", "delta": map[string]any{"stop_reason": reason, "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 1}},
			{"type": "message_stop"},
		}
	}
	var stream strings.Builder
	for _, event := range events {
		data, _ := json.Marshal(event)
		fmt.Fprintf(&stream, "event: %s\ndata: %s\n\n", event["type"], data)
	}
	return stream.String()
}

// The test server only needs complete masked client frames and unmasked replies.
// Keep the protocol fixture local instead of adding a runtime WebSocket dependency.
func piConnectionReadFrame(reader io.Reader) (byte, []byte, error) {
	var header [2]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return 0, nil, err
	}
	if header[0]&0x80 == 0 || header[1]&0x80 == 0 {
		return 0, nil, fmt.Errorf("expected complete masked WebSocket frame")
	}
	size := uint64(header[1] & 0x7f)
	if size == 126 {
		var extended [2]byte
		if _, err := io.ReadFull(reader, extended[:]); err != nil {
			return 0, nil, err
		}
		size = uint64(binary.BigEndian.Uint16(extended[:]))
	} else if size == 127 {
		var extended [8]byte
		if _, err := io.ReadFull(reader, extended[:]); err != nil {
			return 0, nil, err
		}
		size = binary.BigEndian.Uint64(extended[:])
	}
	if size > 1<<20 {
		return 0, nil, fmt.Errorf("unexpected WebSocket payload length %d", size)
	}
	var mask [4]byte
	if _, err := io.ReadFull(reader, mask[:]); err != nil {
		return 0, nil, err
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(reader, data); err != nil {
		return 0, nil, err
	}
	for i := range data {
		data[i] ^= mask[i%4]
	}
	return header[0] & 0x0f, data, nil
}

func piConnectionWriteFrame(writer io.Writer, opcode byte, data []byte) error {
	var frame bytes.Buffer
	frame.WriteByte(0x80 | opcode)
	if len(data) < 126 {
		frame.WriteByte(byte(len(data)))
	} else {
		frame.WriteByte(127)
		_ = binary.Write(&frame, binary.BigEndian, uint64(len(data)))
	}
	frame.Write(data)
	_, err := writer.Write(frame.Bytes())
	return err
}
