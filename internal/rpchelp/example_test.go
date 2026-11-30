package rpchelp

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestMinimalExampleArguments(t *testing.T) {
	c := exampleCatalog()
	for _, tc := range []struct {
		action string
		fields []string
	}{
		{"getDashboard", []string{"dashboardId"}},
		{"updateHtmlPage", []string{"content", "entryId"}},
		{"createDashboard", []string{"entry"}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			raw, err := c.Schema(tc.action, "on-premises")
			if err != nil {
				t.Fatal(err)
			}
			schema, err := compileSchema(raw)
			if err != nil {
				t.Fatal(err)
			}
			example := minimalExample(schema)
			var fields map[string]any
			if err := json.Unmarshal(example, &fields); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(slices.Sorted(maps.Keys(fields)), tc.fields) {
				t.Fatalf("expected only %v in %s", tc.fields, example)
			}
			if tc.action == "getDashboard" && fields["dashboardId"] != "your-dashboard-id" {
				t.Fatalf("missing ID placeholder in %s", example)
			}
			if tc.action == "createDashboard" {
				entry := fields["entry"].(map[string]any)
				if !slices.Equal(slices.Sorted(maps.Keys(entry)), []string{"data", "meta"}) {
					t.Fatalf("expected only data and meta in %s", example)
				}
			}
		})
	}
}

func TestCatalogMinimalExamplesValidate(t *testing.T) {
	c := exampleCatalog()
	for action, op := range c.Actions {
		if len(op.Schema) == 0 {
			continue
		}
		t.Run(action, func(t *testing.T) {
			raw, err := c.argumentSchema(op)
			if err != nil {
				t.Fatal(err)
			}
			schema, err := compileSchema(raw)
			if err != nil {
				t.Fatal(err)
			}
			example := minimalExample(schema)
			var fields map[string]any
			if err := json.Unmarshal(example, &fields); err != nil || fields == nil {
				t.Fatalf("expected a JSON object, got %q", example)
			}
			if err := schema.Validate(fields); err != nil {
				t.Fatalf("invalid example %s: %v", example, err)
			}
		})
	}
}

func TestHostedCatalogVariantExample(t *testing.T) {
	c := Catalog{Actions: map[string]operation{
		"createSparkApplication": {Schema: json.RawMessage(`{
			"type": "object",
			"anyOf": [
				{"properties":{"clusterId":{"type":"string"},"file":{"type":"string"}},"required":["clusterId","file"]},
				{"properties":{"clusterId":{"type":"string"},"image":{"type":"string"}},"required":["image","clusterId"]}
			]
		}`)},
	}}
	var help strings.Builder
	if err := c.Write(&help, "createSparkApplication", "cloud", "work"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(help.String(), "Required: clusterId\nAdditional argument requirements depend on the variant.") {
		t.Fatal(help.String())
	}
	schema, err := c.compileOperation(c.Actions["createSparkApplication"])
	if err != nil {
		t.Fatal(err)
	}
	example := minimalExample(schema)
	var fields map[string]any
	if err := json.Unmarshal(example, &fields); err != nil || len(fields) != 2 || fields["clusterId"] != "your-cluster-id" {
		t.Fatalf("incomplete Spark argument example: %s", example)
	}
	if err := c.ValidateArgs("createSparkApplication", "work", example); err != nil {
		t.Fatal(err)
	}
}

func TestParentDefinesAlternativeFields(t *testing.T) {
	for _, keyword := range []string{"anyOf", "oneOf"} {
		t.Run(keyword, func(t *testing.T) {
			raw := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"},"alias":{"type":"string"}},"` + keyword + `":[{"required":["id"]},{"required":["alias"]}]}`)
			c := Catalog{Actions: map[string]operation{"find": {Schema: raw}}}
			var help strings.Builder
			if err := c.Write(&help, "find", "cloud", "work"); err != nil {
				t.Fatal(err)
			}
			example := json.RawMessage(`{"id":"your-id"}`)
			command := ExampleCommands("find", string(example), " --profile=work")
			if !strings.Contains(help.String(), "datalens rpc find JSON --profile=work") || !strings.Contains(help.String(), command) {
				t.Errorf("expected required JSON and a complete variant: %s", &help)
			}
			if err := c.ValidateArgs("find", "work", json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), command) {
				t.Errorf("expected a complete variant in the validation error: %v", err)
			}
			if err := c.ValidateArgs("find", "work", example); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDocumentedArgumentExamples(t *testing.T) {
	const integerSchema = `{"type":"object","properties":{"i":{"type":"integer","minimum":1}},"required":["i"]}`
	const large = `{"i":9007199254740993}`
	const uuidSchema = `{"type":"object","properties":{"id":{"type":"string","format":"uuid"}},"required":["id"]}`
	const uuid = `{"id":"243bafde-799e-40e8-9400-0b10f30375ce"}`
	for _, tc := range []struct{ name, schema, example, help, validation string }{
		{"valid documented", integerSchema, large, large, `{"i":1}`},
		{"invalid documented", integerSchema, `{"i":0}`, `{"i":1}`, `{"i":1}`},
		{"unrepresentable documented", integerSchema, `{"i":1e9999999999999999999}`, `{"i":1}`, `{"i":1}`},
		{"only documented", uuidSchema, uuid, uuid, uuid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Catalog{Actions: map[string]operation{"get": {Schema: json.RawMessage(tc.schema), Example: json.RawMessage(tc.example)}}}
			var help strings.Builder
			if err := c.Write(&help, "get", "cloud", "work"); err != nil {
				t.Fatal(err)
			}
			if want := ExampleCommands("get", tc.help, " --profile=work"); !strings.Contains(help.String(), want) {
				t.Errorf("help missing %s: %s", want, &help)
			}
			err := c.ValidateArgs("get", "work", json.RawMessage(`{}`))
			if want := ExampleCommands("get", tc.validation, " --profile=work"); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("validation error missing %s: %v", want, err)
			}
		})
	}
}

func TestCallableObjectExamples(t *testing.T) {
	for _, tc := range []struct{ name, schema, example string }{
		{"branches in reference", `{"$defs":{"Base":{"properties":{"kind":{"type":"string","pattern":"^[AB]$"}},"oneOf":[{"properties":{"kind":{"const":"A"}}},{"properties":{"kind":{"const":"B"}}}]}},"$ref":"#/$defs/Base","required":["kind"]}`, `{"kind":"A"}`},
		{"branches alongside reference", `{"$defs":{"Base":{"properties":{"kind":{"type":"string","pattern":"^[AB]$"}}}},"$ref":"#/$defs/Base","required":["kind"],"oneOf":[{"properties":{"kind":{"const":"A"}}},{"properties":{"kind":{"const":"B"}}}]}`, `{"kind":"A"}`},
		{"UUID alternatives", `{"properties":{"id":{"type":"string","format":"uuid"},"projectId":{"type":"string","format":"uuid"}},"oneOf":[{"required":["id"]},{"required":["projectId"]}]}`, `{"id":"00000000-0000-4000-8000-000000000000"}`},
		{"nullable root", `{"anyOf":[{"type":"null"},{"type":"object","properties":{"id":{"type":"number"}},"required":["id"]}]}`, `{"id":1}`},
		{"reference with required sibling", `{"$defs":{"Base":{"type":"object","properties":{"id":{"type":"integer","minimum":7}}}},"$ref":"#/$defs/Base","required":["id"]}`, `{"id":7}`},
		{"required only", `{"required":["id"]}`, `{"id":"your-id"}`},
		{"nested nullable", `{"required":["item"],"properties":{"item":{"anyOf":[{"type":"null"},{"type":"object","required":["id"]}]}}}`, `{"item":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Catalog{Actions: map[string]operation{"get": {Schema: json.RawMessage(tc.schema)}}}
			var help strings.Builder
			if err := c.Write(&help, "get", "cloud", "work"); err != nil {
				t.Fatal(err)
			}
			command := ExampleCommands("get", tc.example, " --profile=work")
			if !strings.Contains(help.String(), command) {
				t.Errorf("help missing %s: %s", command, &help)
			}
			if err := c.ValidateArgs("get", "work", json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), command) {
				t.Errorf("validation missing %s: %v", command, err)
			}
			if err := c.ValidateArgs("get", "work", json.RawMessage(tc.example)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestUnsatisfiableObjectExamples(t *testing.T) {
	for _, raw := range []string{
		`{"type":"object","required":["id"],"additionalProperties":false}`,
		`{"type":"object","required":["next"],"properties":{"next":{"$ref":"#"}}}`,
	} {
		schema, err := compileSchema(json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		if example := minimalExample(schema); len(example) != 0 {
			t.Errorf("unusable example for %s: %s", raw, example)
		}
	}
}
