package goandbypasscloudflare

import (
	"encoding/json"
	"strings"
	"testing"
)

type captureBackend struct {
	method string
	params json.RawMessage
}

func (c *captureBackend) Call(_ string, method string, params json.RawMessage) (json.RawMessage, error) {
	c.method = method
	c.params = append(json.RawMessage(nil), params...)
	return json.RawMessage(`{"result":{"value":"ok"}}`), nil
}

func (c *captureBackend) Subscribe(string, func(string, json.RawMessage)) {}
func (c *captureBackend) Close() error                                    { return nil }

func TestCamoufoxMainWorldEvaluationArgs(t *testing.T) {
	be := &captureBackend{}
	b := &camoufoxBridge{backend: be}
	got, err := b.callMainWorldInContext("sess", "ctx-1", "window.answer")
	if err != nil || string(got) != `"ok"` {
		t.Fatalf("callMainWorldInContext: got=%s err=%v", got, err)
	}
	if be.method != "Runtime.callFunction" {
		t.Fatalf("method = %q", be.method)
	}
	var params struct {
		ExecutionContextID  string `json:"executionContextId"`
		FunctionDeclaration string `json:"functionDeclaration"`
		Args                []struct {
			Value any `json:"value"`
		} `json:"args"`
		ReturnByValue bool `json:"returnByValue"`
	}
	if err := json.Unmarshal(be.params, &params); err != nil {
		t.Fatal(err)
	}
	if params.ExecutionContextID != "ctx-1" || !strings.Contains(params.FunctionDeclaration, "utilityScript.evaluate") || !params.ReturnByValue {
		t.Fatalf("unexpected params: %+v", params)
	}
	// Camoufox only enters its main-world hatch when args has more than four
	// entries and args[3] is the mw:-prefixed expression. args[1] must be false
	// for expression evaluation and args[4] is the zero argument count.
	if len(params.Args) != 5 {
		t.Fatalf("expected 5 args, got %d: %+v", len(params.Args), params.Args)
	}
	if params.Args[0].Value != nil || params.Args[1].Value != false || params.Args[2].Value != true {
		t.Fatalf("unexpected arg prefix: %+v", params.Args)
	}
	if params.Args[3].Value != "mw:window.answer" || params.Args[4].Value != float64(0) {
		t.Fatalf("unexpected expression/argCount: %+v", params.Args)
	}
}
