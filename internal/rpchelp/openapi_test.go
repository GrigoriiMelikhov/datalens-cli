package rpchelp

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestOpenAPIReferencesAndExamples(t *testing.T) {
	const doc = `{
		"openapi":"3.1.0","info":{"version":"3"},
		"paths":{
			"/rpc/save":{"post":{"summary":"Save an item","requestBody":{"$ref":"#/components/requestBodies/Body"}}},
			"/rpc/ping":{"post":{"description":"Ping"}},
			"/health":{"post":{}}
		},
		"components":{
			"requestBodies":{"Body":{"content":{"application/json":{
				"schema":{"$ref":"#/components/schemas/Arg"},
				"examples":{"saved":{"$ref":"#/components/examples/Saved"}}
			}}}},
			"examples":{"Saved":{"value":{"id":9007199254740993}}},
			"schemas":{
				"Arg":{"properties":{"next":{"$ref":"#/components/schemas/Node~1Child"},"metadata":{"const":{"$ref":"literal"}}}},
				"Node/Child":{"properties":{"child":{"$ref":"#/components/schemas/Leaf"}}},
				"Leaf":{"properties":{"child":{"$ref":"#/components/schemas/Node~1Child"}}},
				"Unused":{"type":"number"}
			}
		}
	}`
	c, err := ParseOpenAPI([]byte(doc), "3")
	if err != nil {
		t.Fatal(err)
	}
	op := c.Actions["save"]
	if len(c.Actions) != 2 || len(c.Actions["ping"].Schema) != 0 || op.Description != "Save an item" ||
		string(op.Example) != `{"id":9007199254740993}` || !slices.Equal(op.Definitions, []string{"Leaf", "Node/Child"}) {
		t.Fatalf("unexpected catalog: %+v", c)
	}
	if len(c.Schemas) != 2 || !bytes.Contains(op.Schema, []byte(`"const":{"$ref":"literal"}`)) {
		t.Fatalf("unexpected schema or definitions: %s, %v", op.Schema, op.Definitions)
	}
}

func TestOpenAPIDiscriminatorWrapper(t *testing.T) {
	const doc = `{"openapi":"3.1.0","info":{"version":"3"},
		"paths":{"/rpc/create":{"post":{"requestBody":{"content":{"application/json":{"schema":{
			"properties":{},"additionalProperties":false,
			"discriminator":{"propertyName":"type","mapping":{"db":"Db","other":"#/components/schemas/Db"}},
			"oneOf":[{"$ref":"#/components/schemas/Db"}]
		}}}}}}},
		"components":{"schemas":{"Db":{"properties":{"type":{"const":"db"}},"required":["type"]}}}
	}`
	c, err := ParseOpenAPI([]byte(doc), "3")
	if err != nil {
		t.Fatal(err)
	}
	schema, err := c.compileOperation(c.Actions["create"])
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		value map[string]any
		valid bool
	}{{map[string]any{"type": "db"}, true}, {map[string]any{"type": "db", "extra": true}, false}} {
		if err := schema.Validate(tc.value); (err == nil) != tc.valid {
			t.Errorf("validation of %v: %v", tc.value, err)
		}
	}
}

func TestOpenAPISkipsUnsupportedOperations(t *testing.T) {
	const doc = `{
		"openapi":"3.1.0","info":{"version":"3"},
		"paths":{
			"/rpc/brokenRoute":{"post":{"requestBody":"bad"}},
			"/rpc/missingRef":{"post":{"requestBody":{"$ref":"#/components/requestBodies/Missing"}}},
			"/rpc/badBody":{"post":{"requestBody":{"$ref":"#/components/requestBodies/Bad"}}},
			"/rpc/badPattern":{"post":{"requestBody":{"content":{"application/json":{"schema":{
				"properties":{"name":{"$ref":"#/components/schemas/BadPattern"}}
			}}}}}},
			"/rpc/conflict":{"post":{"requestBody":{"content":{"application/json":{"schema":{
				"$defs":{"Id":{"type":"number"}},"properties":{"id":{"$ref":"#/components/schemas/Id"}}
			}}}}}},
			"/rpc/good":{"post":{"requestBody":{"content":{"application/json":{"schema":{
				"$defs":{"Local":{"type":"number"}},"properties":{"id":{"$ref":"#/components/schemas/Id"}},"required":["id"]
			}}}}}}
		},
		"components":{"requestBodies":{"Bad":"bad"},"schemas":{"BadPattern":{"type":"string","pattern":"^(?!x)"},"Id":{"type":"string"}}}
	}`
	c, err := ParseOpenAPI([]byte(doc), "3")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Actions) != 1 || len(c.Schemas) != 1 || c.Schemas["Id"] == nil {
		t.Fatalf("unexpected catalog: %+v", c)
	}
	schema, err := c.Schema("good", "cloud")
	if err != nil {
		t.Fatal(err)
	}
	var docSchema struct {
		Defs map[string]json.RawMessage `json:"$defs"`
	}
	if err := json.Unmarshal(schema, &docSchema); err != nil || bytes.Count(schema, []byte(`"$defs":`)) != 1 ||
		string(docSchema.Defs["Local"]) != `{"type":"number"}` || string(docSchema.Defs["Id"]) != `{"type":"string"}` {
		t.Fatalf("incorrectly bundled definitions: %s, %v", schema, err)
	}
	if err := c.ValidateArgs("good", "", json.RawMessage(`{"id":42}`)); err == nil {
		t.Fatal("invalid id accepted")
	}
}

func TestOpenAPIRequestBodyAliases(t *testing.T) {
	const doc = `{
		"openapi":"3.1.0","info":{"version":"3"},
		"paths":{
			"/rpc/create":{"post":{"requestBody":{"$ref":"#/components/requestBodies/Alias"}}},
			"/rpc/cycle":{"post":{"requestBody":{"$ref":"#/components/requestBodies/Loop"}}},
			"/rpc/missing":{"post":{"requestBody":{"$ref":"#/components/requestBodies/MissingAlias"}}}
		},
		"components":{"requestBodies":{
			"Alias":{"$ref":"#/components/requestBodies/Body"},
			"Body":{"content":{"application/json":{"schema":{"required":["id"]}}}},
			"Loop":{"$ref":"#/components/requestBodies/Loop"},
			"MissingAlias":{"$ref":"#/components/requestBodies/Missing"}
		}}
	}`
	c, err := ParseOpenAPI([]byte(doc), "3")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Schema("create", "cloud"); err != nil {
		t.Error(err)
	}
	var help strings.Builder
	if err := c.Write(&help, "create", "cloud", "work"); err != nil || !strings.Contains(help.String(), "Required: id") {
		t.Errorf("missing required id in help: %s (%v)", help.String(), err)
	}
	if err := c.ValidateArgs("create", "", json.RawMessage(`{}`)); err == nil {
		t.Error("missing required id accepted")
	}
	for _, action := range []string{"cycle", "missing"} {
		if _, ok := c.Actions[action]; ok {
			t.Errorf("broken alias %s is documented", action)
		}
		if err := c.ValidateArgs(action, "", json.RawMessage(`{}`)); err != nil {
			t.Errorf("undocumented action %s should remain callable: %v", action, err)
		}
	}
}

func TestOpenAPILocalDefinitionScopes(t *testing.T) {
	const doc = `{
		"openapi":"3.1.0","info":{"version":"3"},
		"paths":{
			"/rpc/save":{"post":{"requestBody":{"content":{"application/json":{"schema":{
				"$defs":{"Value":{"type":"integer"}},
				"properties":{"outer":{"$ref":"#/$defs/Value"},"nested":{"$ref":"#/components/schemas/Nested"},"item":{"$ref":"#/components/schemas/Item~1Key"}}
			}}}}}},
			"/rpc/unresolved":{"post":{"requestBody":{"content":{"application/json":{"schema":{
				"properties":{"external":{"$ref":"#/components/schemas/Nested"},"local":{"$ref":"#/$defs/Nested"}}
			}}}}}}
		},
		"components":{"schemas":{"Nested":{
			"$id":"https://example.test/Nested","$defs":{"Value":{"type":"string"}},
			"properties":{"inner":{"$ref":"#/$defs/Value"}}
		},"Item/Key":{"$defs":{"Value":{"type":"boolean"}},"$ref":"#/$defs/Value"}}}
	}`
	c, err := ParseOpenAPI([]byte(doc), "3")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Schema("save", "cloud"); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Actions["unresolved"]; ok {
		t.Error("unresolved local definition bound to an unrelated component")
	}
	for _, tc := range []struct {
		args  string
		valid bool
	}{
		{`{"outer":42,"nested":{"inner":"word"},"item":true}`, true},
		{`{"item":42}`, false},
		{`{"outer":"word","nested":{"inner":"word"}}`, false},
		{`{"outer":42,"nested":{"inner":42}}`, false},
	} {
		err := c.ValidateArgs("save", "", json.RawMessage(tc.args))
		if (err == nil) != tc.valid {
			t.Errorf("ValidateArgs(%s) = %v; want valid=%v", tc.args, err, tc.valid)
		}
	}
}

func TestOpenAPIExampleSelection(t *testing.T) {
	const uuid = "123e4567-e89b-12d3-a456-426614174000"
	const doc = `{"openapi":"3.1.0","info":{"version":"3"},"paths":{"/rpc/save":{"post":{
		"requestBody":{"content":{"application/json":{
			"schema":{"required":["id"],"properties":{"id":{"type":"string","format":"uuid"}}},
			"examples":{
				"a":{"$ref":"https://example.test/examples.json"},
				"b":{"$ref":"#/components/examples/Missing"},
				"c":{"value":{"id":"bad"}},
				"d":{"value":{"id":"` + uuid + `"}}
			}
		}}}
	}}}}`
	c, err := ParseOpenAPI([]byte(doc), "3")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Schema("save", "cloud"); err != nil {
		t.Fatal(err)
	}
	var help strings.Builder
	if err := c.Write(&help, "save", "cloud", "work"); err != nil || !strings.Contains(help.String(), uuid) {
		t.Fatalf("help lacks the usable example: %s (%v)", help.String(), err)
	}
	if err := c.ValidateArgs("save", "work", json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), uuid) {
		t.Errorf("invalid arguments lack the usable example: %v", err)
	}
}

func TestOpenAPIReferencedPathItemsAndMediaTypes(t *testing.T) {
	const doc = `{"openapi":"3.1.0","info":{"version":"3"},
		"paths":{
			"/rpc/create":{"$ref":"#/components/pathItems/Alias"},
			"/rpc/local":{"$ref":"#/components/pathItems/Alias","post":{"summary":"Explicit"}},
			"/rpc/missing":{"$ref":"#/components/pathItems/Missing"},
			"/rpc/cycle":{"$ref":"#/components/pathItems/Cycle"},
			"/rpc/exact":{"post":{"requestBody":{"content":{
				"application/json; charset=utf-8":{"schema":{"required":["wrong"]}},
				"application/json":{"schema":{"required":["exact"]}}
			}}}}
		},
		"components":{"pathItems":{
			"Alias":{"$ref":"#/components/pathItems/Create"},
			"Cycle":{"$ref":"#/components/pathItems/Cycle"},
			"Create":{"post":{"requestBody":{"content":{
				"text/plain":{"schema":{"required":["text"]}},
				"application/json; charset=utf-8":{"schema":{"required":["first"]}},
				"application/json; version=2":{"schema":{"required":["second"]}}
			}}}}
		}}
	}`
	c, err := ParseOpenAPI([]byte(doc), "3")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Actions) != 3 || c.Actions["local"].Description != "Explicit" {
		t.Errorf("unexpected actions: %v", c.Actions)
	}
	for action, key := range map[string]string{"create": "first", "exact": "exact"} {
		if _, err := c.Schema(action, "cloud"); err != nil {
			t.Error(err)
		}
		if err := c.ValidateArgs(action, "", json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s expected required %q, got %v", action, key, err)
		}
	}
}

func TestOpenAPIRequestMediaMatchesUnversionedJSON(t *testing.T) {
	for _, tc := range []struct {
		media []string
		want  string
	}{
		{[]string{"application/json; version=2"}, ""},
		{[]string{"application/json; charset=iso-8859-1"}, ""},
		{[]string{"application/json; charset=utf-8; revision=1", "text/*", "*/*"}, "*/*"},
		{[]string{"application/json; version=2", "application/*", "*/*"}, "application/*"},
		{[]string{"application/*; charset=UTF-8", "application/json; charset=UTF-8"}, "application/json; charset=UTF-8"},
		{[]string{"application/json; charset=utf-8", "APPLICATION/JSON"}, "APPLICATION/JSON"},
	} {
		body := apiRequestBody{Content: make(map[string]apiMedia)}
		for _, name := range tc.media {
			body.Content[name] = apiMedia{Example: json.RawMessage(name)}
		}
		if got := string(body.jsonMedia().Example); got != tc.want {
			t.Errorf("%v selected %q, want %q", tc.media, got, tc.want)
		}
	}
}

func TestOpenAPIExamplesThroughSchemaAliases(t *testing.T) {
	const uuid = "123e4567-e89b-12d3-a456-426614174000"
	const doc = `{
		"openapi":"3.1.0","info":{"version":"3"},
		"paths":{
			"/rpc/save":{"post":{"requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Alias","required":["scope"]}}}}}},
			"/rpc/cycle":{"post":{"requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Loop"}}}}}}
		},
		"components":{"schemas":{
			"Alias":{"$ref":"#/components/schemas/Details","properties":{"scope":{"const":"work"}}},
			"Details":{"required":["id"],"properties":{"id":{"type":"string","format":"uuid"}},
				"example":{"id":"` + uuid + `"},"examples":[{"scope":"work","id":"` + uuid + `"}]},
			"Loop":{"$ref":"#/components/schemas/Loop","example":{}}
		}}
	}`
	c, err := ParseOpenAPI([]byte(doc), "3")
	if err != nil {
		t.Fatal(err)
	}
	schema, err := c.Schema("save", "cloud")
	if err != nil || !bytes.Contains(schema, []byte(uuid)) {
		t.Fatalf("missing referenced schema annotations: %s, %v", schema, err)
	}
	want := `{"scope":"work","id":"` + uuid + `"}`
	if got := string(c.Actions["save"].Example); got != want {
		t.Errorf("cached example %q, want %q", got, want)
	}
	var help strings.Builder
	if err := c.Write(&help, "save", "cloud", "work"); err != nil || !strings.Contains(help.String(), uuid) {
		t.Errorf("help missing referenced example: %s (%v)", help.String(), err)
	}
	if err := c.ValidateArgs("save", "", json.RawMessage(want)); err != nil {
		t.Error(err)
	}
	if err := c.ValidateArgs("save", "", json.RawMessage(`{"id":"`+uuid+`"}`)); err == nil {
		t.Error("sibling required constraint was lost")
	}
	if len(c.Actions["cycle"].Example) != 0 {
		t.Error("cycle supplied a usable example")
	}
}

func TestOpenAPIExampleFromNestedResource(t *testing.T) {
	const doc = `{"openapi":"3.1.0","info":{"version":"3"},"paths":{"/rpc/get":{"post":{
		"requestBody":{"content":{"application/json":{"schema":{
			"$ref":"#/$defs/Model/properties/item",
			"$defs":{"Model":{"$id":"https://example.test/Model","properties":{"item":{"$ref":"#/$defs/Leaf"}},
				"$defs":{"Leaf":{"properties":{"id":{"type":"integer"}},"example":{"id":42}}}}}
		}}}}
	}}}}`
	c, err := ParseOpenAPI([]byte(doc), "3")
	if err != nil {
		t.Fatal(err)
	}
	if got := string(c.Actions["get"].Example); got != `{"id":42}` {
		t.Errorf("wrong example from nested resource: %q", got)
	}
}

func TestInvalidOpenAPI(t *testing.T) {
	const doc = `{"openapi":"3.1.0","info":{"version":"3"},"paths":{"/rpc/test":{"post":{
		"requestBody":{"content":{"application/json":{"schema":{"type":"string"}}}}
	}}}}`
	for _, text := range []string{
		doc + "{}",
		strings.Replace(doc, `"3"`, `"4"`, 1),
		strings.Replace(doc, "/rpc/test", "/health", 1),
		strings.Replace(doc, `"type":"string"`, `"type":"unknown"`, 1),
		strings.Replace(doc, `"type":"string"`, `"$ref":"#/components/schemas/Missing"`, 1),
		strings.Replace(doc, `"type":"string"`, `"$ref":"https://example.com/schema"`, 1),
	} {
		if _, err := ParseOpenAPI([]byte(text), "3"); err == nil {
			t.Errorf("invalid document accepted: %s", text)
		}
	}
}

func TestOpenAPICloudPromptPattern(t *testing.T) {
	const raw = `{"type":"string","pattern":"[^\\s\\u001c-\\u001f\\u0085]|\\ufeff"}`
	schema, err := compileSchema(json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"", " \t", "\u0085", "\u001f", "\u00a0", "\u2029"} {
		if err := schema.Validate(value); err == nil {
			t.Errorf("blank prompt %q accepted", value)
		}
	}
	for _, value := range []string{"\ufeff", " заполни "} {
		if err := schema.Validate(value); err != nil {
			t.Errorf("prompt %q rejected: %v", value, err)
		}
	}
}
