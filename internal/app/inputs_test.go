package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestInputsProfileIsTheVaniCatalog(t *testing.T) {
	a, err := New(context.Background(), Config{Root: "../..", Bank: filepath.Join(t.TempDir(), "missing-bank")})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	binding, err := a.inputsProfile(InputsApplication)
	if err != nil {
		t.Fatal(err)
	}
	if binding.Profile.Kind != ProfileKindInputs || binding.Profile.WindowTitle != "" {
		t.Fatalf("profile = %+v", binding.Profile)
	}
	want := []string{"given_name", "family_name", "email", "phone", "city", "country", "linkedin", "github", "website"}
	if len(binding.Profile.Parameters) != len(want) {
		t.Fatalf("parameters = %+v", binding.Profile.Parameters)
	}
	for i, name := range want {
		p := binding.Profile.Parameters[i]
		if p.Name != name || p.Type != "string" || !p.Sensitive {
			t.Fatalf("parameter %d = %+v", i, p)
		}
		if p.Name == "member_id" || p.Name == "subaccount_name" {
			t.Fatalf("inputs catalog reuses %s", p.Name)
		}
	}
	bank, err := os.ReadFile("../../policies/jarvis-bank.json")
	if err != nil {
		t.Fatal(err)
	}
	if string(binding.PolicyBytes) == string(bank) {
		t.Fatal("inputs policy reuses jarvis-bank.json")
	}
	var asBank PolicyDocument
	if err = workflow.DecodeStrict(binding.PolicyBytes, &asBank); err == nil {
		t.Fatal("inputs policy decoded as the bank allowlist")
	}
	var asInputs inputsPolicy
	if err = workflow.DecodeStrict(bank, &asInputs); err == nil {
		t.Fatal("bank policy decoded as an inputs catalog")
	}
}

func TestInputsProfileRejectsTheBankPolicyAndAWiderCatalog(t *testing.T) {
	root := t.TempDir()
	installVaniInputs(t, root)
	bank, err := os.ReadFile("../../policies/jarvis-bank.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "policies", "vani.json"), bank, 0600); err != nil {
		t.Fatal(err)
	}
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err = a.inputsProfile(InputsApplication); err == nil {
		t.Fatal("inputs profile accepted policies/jarvis-bank.json")
	}

	installVaniInputs(t, root)
	raw, err := os.ReadFile(filepath.Join(root, "profiles", "vani.json"))
	if err != nil {
		t.Fatal(err)
	}
	var profile Profile
	if err = json.Unmarshal(raw, &profile); err != nil {
		t.Fatal(err)
	}
	profile.Parameters = append(profile.Parameters, workflow.Parameter{Name: "middle_name", Type: "string", Sensitive: true})
	raw, err = json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "profiles", "vani.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = a.inputsProfile(InputsApplication); err == nil || !strings.Contains(err.Error(), "widens") {
		t.Fatalf("inputs profile widened the catalog: %v", err)
	}
	profile.Parameters[len(profile.Parameters)-1] = workflow.Parameter{Name: "member_id", Type: "string", Sensitive: true}
	raw, err = json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "profiles", "vani.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = a.inputsProfile(InputsApplication); err == nil || !strings.Contains(err.Error(), "member_id") {
		t.Fatalf("inputs profile reused member_id: %v", err)
	}

	installVaniInputs(t, root)
	raw, err = os.ReadFile(filepath.Join(root, "profiles", "vani.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &profile); err != nil {
		t.Fatal(err)
	}
	profile.WindowTitle = "Vani"
	raw, err = json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "profiles", "vani.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = a.inputsProfile(InputsApplication); err == nil || !strings.Contains(err.Error(), "window") {
		t.Fatalf("inputs profile accepted a window title: %v", err)
	}
}

func TestInputsCRUDWithoutBankExecutableSucceeds(t *testing.T) {
	root := t.TempDir()
	installVaniInputs(t, root)
	const secret = "contact-secret-example-9f3a"
	a, err := New(context.Background(), Config{Root: root, Bank: filepath.Join(root, "missing-bank")})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err = a.inputsPut(context.Background(), InputsApplication, "email", workflow.Value{Type: "string", Text: secret}); err != nil {
		t.Fatal(err)
	}
	value, err := a.inputsGet(context.Background(), InputsApplication, "email")
	if err != nil {
		t.Fatalf("inputsGet without bank executable failed: %v", err)
	}
	if value != (workflow.Value{Type: "string", Text: secret}) {
		t.Fatalf("inputsGet = %+v", value)
	}
	keys, err := a.inputsList(context.Background(), InputsApplication)
	if err != nil {
		t.Fatalf("inputsList without bank executable failed: %v", err)
	}
	if strings.Join(keys, ",") != "email" {
		t.Fatalf("keys = %v", keys)
	}
	deleted, err := a.inputsDelete(context.Background(), InputsApplication, "email")
	if err != nil || !deleted {
		t.Fatalf("inputsDelete without bank executable = %v, %v", deleted, err)
	}
	keys, err = a.inputsList(context.Background(), InputsApplication)
	if err != nil {
		t.Fatalf("inputsList after delete failed: %v", err)
	}
	if len(keys) != 0 {
		t.Fatalf("keys after delete = %v", keys)
	}
}

func TestInputsServeRoundTripRedactsTheLog(t *testing.T) {
	root := t.TempDir()
	installVaniInputs(t, root)
	bank := filepath.Join(root, "bank-placeholder")
	if err := os.WriteFile(bank, []byte("not executed"), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := New(context.Background(), Config{Root: root, Bank: bank})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	const secret = "contact-secret-example-9f3a"
	const phone = "contact-phone-example-4412"
	put := inputsCall(t, a, "jarvis.inputs.put", map[string]any{
		"application": InputsApplication,
		"key":         "email",
		"value":       map[string]string{"type": "string", "text": secret},
	})
	if !put.OK || strings.Contains(string(put.Result), secret) || string(put.Result) != `{"stored":true}` {
		t.Fatalf("put = %+v %s", put, put.Result)
	}
	phonePut := inputsCall(t, a, "jarvis.inputs.put", map[string]any{
		"application": InputsApplication,
		"key":         "phone",
		"value":       map[string]string{"type": "string", "text": phone},
	})
	if !phonePut.OK {
		t.Fatalf("phone put = %+v", phonePut)
	}
	listed := inputsCall(t, a, "jarvis.inputs.list-keys", map[string]string{"application": InputsApplication})
	if !listed.OK || strings.Contains(string(listed.Result), secret) || strings.Contains(string(listed.Result), phone) {
		t.Fatalf("list = %s", listed.Result)
	}
	var keys struct {
		Keys []string `json:"keys"`
	}
	if err = json.Unmarshal(listed.Result, &keys); err != nil {
		t.Fatal(err)
	}
	if strings.Join(keys.Keys, ",") != "email,phone" {
		t.Fatalf("keys = %v", keys.Keys)
	}
	got := inputsCall(t, a, "jarvis.inputs.get", map[string]string{"application": InputsApplication, "key": "email"})
	if !got.OK || !strings.Contains(string(got.Result), secret) {
		t.Fatalf("get = %+v %s", got, got.Result)
	}
	const replaced = "contact-secret-example-replaced"
	again := inputsCall(t, a, "jarvis.inputs.put", map[string]any{
		"application": InputsApplication,
		"key":         "email",
		"value":       map[string]string{"type": "string", "text": replaced},
	})
	if !again.OK || strings.Contains(string(again.Result), replaced) {
		t.Fatalf("replace = %+v %s", again, again.Result)
	}
	got = inputsCall(t, a, "jarvis.inputs.get", map[string]string{"application": InputsApplication, "key": "email"})
	if !got.OK || !strings.Contains(string(got.Result), replaced) || strings.Contains(string(got.Result), secret) {
		t.Fatalf("replaced get = %s", got.Result)
	}
	logRaw, err := os.ReadFile(filepath.Join(root, ".local", "inputs", "serve.log"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(logRaw), secret) || strings.Contains(string(logRaw), phone) || strings.Contains(string(logRaw), replaced) || !strings.Contains(string(logRaw), "[redacted]") {
		t.Fatalf("serve log did not redact stored values: %s", logRaw)
	}

	rejected := inputsCall(t, a, "jarvis.inputs.put", map[string]any{
		"application": InputsApplication,
		"key":         "member_id",
		"value":       map[string]string{"type": "string", "text": secret},
		"extra":       "no",
	})
	if rejected.OK || strings.Contains(rejected.Error.Message, secret) {
		t.Fatalf("malformed put = %+v", rejected)
	}
	oversized := strings.Repeat("x", 65537)
	if err = a.inputsPut(context.Background(), InputsApplication, "city", workflow.Value{Type: "string", Text: oversized}); err == nil || strings.Contains(err.Error(), oversized[:32]) {
		t.Fatalf("oversized put = %v", err)
	}
	if err = a.inputsPut(context.Background(), InputsApplication, "city", workflow.Value{Type: "string"}); err == nil {
		t.Fatal("empty value stored")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = a.inputsGet(ctx, InputsApplication, "email"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled get = %v", err)
	}
}

// Redacting a value out of a log line by search-and-replace fails when stored
// values overlap the fixed log text: the longer value is replaced first and the
// shorter one is left half in the clear. Values therefore never enter the line.
func TestInputsLogNeverContainsValuesEvenWhenStoredValuesOverlap(t *testing.T) {
	root := t.TempDir()
	installVaniInputs(t, root)
	bank := filepath.Join(root, "bank-placeholder")
	if err := os.WriteFile(bank, []byte("not executed"), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := New(context.Background(), Config{Root: root, Bank: bank})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ctx := context.Background()
	const email = "abcdefghijkl"
	// A second stored value that spells the log's fixed text followed by the head
	// of the first one, so it is longer than the first and is replaced first.
	const overlap = "key=email value=ab"
	if err = a.inputsPut(ctx, InputsApplication, "email", workflow.Value{Type: "string", Text: email}); err != nil {
		t.Fatal(err)
	}
	if err = a.inputsPut(ctx, InputsApplication, "city", workflow.Value{Type: "string", Text: overlap}); err != nil {
		t.Fatal(err)
	}
	if _, err = a.inputsGet(ctx, InputsApplication, "email"); err != nil {
		t.Fatal(err)
	}
	if _, err = a.inputsList(ctx, InputsApplication); err != nil {
		t.Fatal(err)
	}
	if deleted, err := a.inputsDelete(ctx, InputsApplication, "email"); err != nil || !deleted {
		t.Fatalf("delete = %v, %v", deleted, err)
	}
	logRaw, err := os.ReadFile(filepath.Join(root, ".local", "inputs", "serve.log"))
	if err != nil {
		t.Fatal(err)
	}
	wantSuffix := []string{
		"op=put actor=person application=vani key=email value=[redacted]",
		"op=put actor=person application=vani key=city value=[redacted]",
		"op=get actor=person application=vani key=email value=[redacted]",
		"op=list-keys actor=person application=vani key=",
		"op=delete actor=person application=vani key=email value=[redacted]",
	}
	got := strings.Split(strings.TrimSpace(string(logRaw)), "\n")
	if len(got) != len(wantSuffix) {
		t.Fatalf("got %d log lines, want %d:\n%s", len(got), len(wantSuffix), logRaw)
	}
	for i, line := range got {
		rest := assertTimestampedLogLine(t, line)
		if rest != wantSuffix[i] {
			t.Fatalf("line %d = %q, want suffix %q", i, line, wantSuffix[i])
		}
	}
}

func assertTimestampedLogLine(t *testing.T, line string) string {
	t.Helper()
	tsPart, rest, ok := strings.Cut(line, " ")
	if !ok || !strings.HasPrefix(tsPart, "ts=") {
		t.Fatalf("log line missing ts= prefix: %q", line)
	}
	ts := strings.TrimPrefix(tsPart, "ts=")
	parsed, err := time.Parse(time.RFC3339, ts)
	if err != nil || !strings.HasSuffix(ts, "Z") || parsed.Location() != time.UTC {
		t.Fatalf("log line timestamp %q is not RFC 3339 UTC: %v", ts, err)
	}
	return rest
}

func TestInputsDeleteAndProfilesViaServe(t *testing.T) {
	root := t.TempDir()
	installVaniInputs(t, root)
	// Also install bank profiles and a second valid inputs profile to verify dynamic discovery.
	for _, name := range []string{"profiles/north.json", "profiles/south.json"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", name))
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(root, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	customProfile := `{"schema_version":1,"tenant":"acme","application":"acme","policy":"acme","kind":"inputs","platforms":["darwin","windows","linux"],"parameters":[{"name":"api_token","type":"string","sensitive":true}]}`
	customPolicy := `{"schema_version":1,"application":"acme","parameters":[{"name":"api_token","type":"string","sensitive":true}]}`
	if err := os.WriteFile(filepath.Join(root, "profiles", "acme.json"), []byte(customProfile), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "policies", "acme.json"), []byte(customPolicy), 0600); err != nil {
		t.Fatal(err)
	}
	// Invalid inputs profile reusing member_id must be skipped.
	badProfile := `{"schema_version":1,"tenant":"bad","application":"bad","policy":"bad","kind":"inputs","platforms":["linux"],"parameters":[{"name":"member_id","type":"string","sensitive":true}]}`
	badPolicy := `{"schema_version":1,"application":"bad","parameters":[{"name":"member_id","type":"string","sensitive":true}]}`
	if err := os.WriteFile(filepath.Join(root, "profiles", "bad.json"), []byte(badProfile), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "policies", "bad.json"), []byte(badPolicy), 0600); err != nil {
		t.Fatal(err)
	}

	a, err := New(context.Background(), Config{Root: root, Bank: filepath.Join(root, "missing-bank")})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	profResp := inputsCall(t, a, "jarvis.inputs.profiles", map[string]any{})
	if !profResp.OK {
		t.Fatalf("profiles = %+v", profResp)
	}
	var discovered struct {
		Profiles []inputsProfileInfo `json:"profiles"`
	}
	if err = json.Unmarshal(profResp.Result, &discovered); err != nil {
		t.Fatal(err)
	}
	if len(discovered.Profiles) != 2 || discovered.Profiles[0].Application != "acme" || discovered.Profiles[1].Application != "vani" {
		t.Fatalf("discovered profiles = %+v", discovered.Profiles)
	}
	if len(discovered.Profiles[1].Parameters) != 9 {
		t.Fatalf("vani parameters = %+v", discovered.Profiles[1].Parameters)
	}

	// Put, delete, verify removed from store and list-keys.
	putResp := inputsCall(t, a, "jarvis.inputs.put", map[string]any{
		"application": InputsApplication,
		"key":         "email",
		"value":       map[string]string{"type": "string", "text": "alice@example.com"},
	})
	if !putResp.OK {
		t.Fatalf("put = %+v", putResp)
	}
	delResp := inputsCall(t, a, "jarvis.inputs.delete", map[string]string{
		"application": InputsApplication,
		"key":         "email",
	})
	if !delResp.OK || string(delResp.Result) != `{"deleted":true}` {
		t.Fatalf("delete = %+v %s", delResp, delResp.Result)
	}
	delAgain := inputsCall(t, a, "jarvis.inputs.delete", map[string]string{
		"application": InputsApplication,
		"key":         "email",
	})
	if !delAgain.OK || string(delAgain.Result) != `{"deleted":false}` {
		t.Fatalf("second delete = %+v %s", delAgain, delAgain.Result)
	}
	badDel := inputsCall(t, a, "jarvis.inputs.delete", map[string]string{
		"application": InputsApplication,
		"key":         "member_id",
	})
	if badDel.OK {
		t.Fatalf("delete unknown key succeeded: %+v", badDel)
	}
	listed := inputsCall(t, a, "jarvis.inputs.list-keys", map[string]string{"application": InputsApplication})
	if !listed.OK || string(listed.Result) != `{"keys":[]}` {
		t.Fatalf("list after delete = %+v %s", listed, listed.Result)
	}
}

func TestInputsLogRotatesPastOneMiBAndRejectsSymlinks(t *testing.T) {
	root := t.TempDir()
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	dir := filepath.Join(root, ".local", "inputs")
	if err = os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "serve.log")
	backupPath := filepath.Join(dir, "serve.log.1")
	prior := strings.Repeat("a", (1<<20)+64) + "\n"
	if err = os.WriteFile(logPath, []byte(prior), 0600); err != nil {
		t.Fatal(err)
	}

	newLine := inputsLogLine("put", "vani", "email", "person")
	if err = a.appendInputsLog(newLine); err != nil {
		t.Fatalf("appendInputsLog rotate failed: %v", err)
	}
	gotBackup, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatalf("read serve.log.1 failed: %v", err)
	}
	if string(gotBackup) != prior {
		t.Fatalf("serve.log.1 length = %d, want %d", len(gotBackup), len(prior))
	}
	gotCurrent, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read serve.log failed: %v", err)
	}
	if strings.TrimSpace(string(gotCurrent)) != newLine {
		t.Fatalf("serve.log = %q, want %q", string(gotCurrent), newLine)
	}
	for _, p := range []string{logPath, backupPath} {
		info, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0600 {
			t.Fatalf("%s perm = %o, want 0600", p, info.Mode().Perm())
		}
	}

	// Symlink backup must be rejected on rotation.
	if err = os.Remove(backupPath); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	if err = os.WriteFile(target, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(target, backupPath); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(logPath, []byte(prior), 0600); err != nil {
		t.Fatal(err)
	}
	if err = a.appendInputsLog(newLine); err == nil {
		t.Fatal("appendInputsLog rotated over symlink serve.log.1")
	}

	// Symlink serve.log must be rejected.
	if err = os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(target, logPath); err != nil {
		t.Fatal(err)
	}
	if err = a.appendInputsLog(newLine); err == nil {
		t.Fatal("appendInputsLog appended to symlink serve.log")
	}
}

func installVaniInputs(t *testing.T, root string) {
	t.Helper()
	for _, dir := range []string{"profiles", "policies"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"profiles/vani.json", "policies/vani.json"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", name))
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(root, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func inputsCall(t *testing.T, a *App, op string, params any) serve.Response {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	input, send := io.Pipe()
	output, receive := io.Pipe()
	defer input.Close()
	defer send.Close()
	defer output.Close()
	defer receive.Close()
	server := serve.New(receive, serve.Options{HardRules: true, Modules: []serve.Module{a}})
	go func() { _ = server.Serve(ctx, input) }()
	replies := make(chan serve.Response, 2)
	go func() {
		decoder := json.NewDecoder(output)
		for {
			var response serve.Response
			if decoder.Decode(&response) != nil {
				return
			}
			replies <- response
		}
	}()
	encoded, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		enc := json.NewEncoder(send)
		for _, request := range []serve.Request{
			{ID: "hello", Op: "hello", Params: json.RawMessage(`{"protocol":1,"host":"inputs-test"}`)},
			{ID: "call", Op: op, Params: encoded},
		} {
			if enc.Encode(request) != nil {
				return
			}
		}
	}()
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	for {
		select {
		case response := <-replies:
			if response.ID == "hello" {
				if !response.OK {
					t.Fatalf("hello failed: %+v", response)
				}
				continue
			}
			if response.ID != "call" {
				t.Fatalf("unexpected response %+v", response)
			}
			return response
		case <-timer.C:
			t.Fatal(op + " did not answer within 20s")
		}
	}
}

// A yolo-mode inputs.put is attributable: the audit line names the agent.
func TestInputsAuditLineNamesTheAgent(t *testing.T) {
	a := &App{cfg: Config{Operator: OperatorAgent}}
	got := inputsLogLine("put", "vani", "email", a.actor())
	rest := assertTimestampedLogLine(t, got)
	if rest != "op=put actor=agent application=vani key=email value=[redacted]" {
		t.Fatalf("audit line %q does not name the agent", got)
	}
}
