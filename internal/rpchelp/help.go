package rpchelp

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

type operation struct {
	Description string          `json:"description,omitempty"`
	Example     json.RawMessage `json:"example,omitempty"`
	Schema      json.RawMessage `json:"schema,omitempty"`
	Definitions []string        `json:"definitions,omitempty"`
}

type Catalog struct {
	Actions map[string]operation       `json:"actions"`
	Schemas map[string]json.RawMessage `json:"schemas"`
}

func editionName(installation string) string {
	switch installation {
	case "cloud":
		return "Cloud"
	case "yateam":
		return "Yandex Team"
	case "on-premises":
		return "On-premises"
	case "stackland":
		return "On-premises (Stackland)"
	}
	return installation
}

func (c *Catalog) Schema(action, installation string) (json.RawMessage, error) {
	edition := editionName(installation)
	op, ok := c.Actions[action]
	if !ok {
		return nil, &output.Error{Code: "RPC_ACTION_UNDOCUMENTED", Message: fmt.Sprintf("No documentation for this RPC action in the %s API reference.", edition), ExitCode: 2}
	}
	if len(op.Schema) == 0 {
		return nil, &output.Error{Code: "RPC_SCHEMA_UNAVAILABLE", Message: fmt.Sprintf("The %s API reference does not describe an argument schema for %s.", edition, action), ExitCode: 2}
	}
	return c.argumentSchema(op)
}

func (c *Catalog) Write(w io.Writer, action, installation, explicitProfile string) error {
	edition := editionName(installation)
	profileFlag := profileOption(explicitProfile)
	op, ok := c.Actions[action]
	if !ok {
		_, err := fmt.Fprintf(w, "Usage:\n  datalens rpc %s [JSON]%s\n\nNo documentation for this RPC action in the %s API reference.\n", action, profileFlag, edition)
		return err
	}
	body, err := c.format(action, edition, profileFlag, op)
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, body)
	return err
}

func (c *Catalog) format(action, edition, profileFlag string, op operation) (string, error) {
	var text strings.Builder
	var schema *jsonschema.Schema
	var fields arguments
	if len(op.Schema) > 0 {
		var err error
		schema, err = c.compileOperation(op)
		if err != nil {
			return "", err
		}
		fields, _ = summarize(schema, map[*jsonschema.Schema]bool{})
	}
	args := "[JSON]"
	if schema != nil && schema.Validate(map[string]any{}) != nil {
		args = "JSON"
	}
	fmt.Fprintf(&text, "Usage:\n  datalens rpc %s %s%s\n\n%s API reference\n", action, args, profileFlag, edition)
	if op.Description != "" {
		fmt.Fprintf(&text, "\n%s\n", op.Description)
	}
	if len(fields.required) > 0 {
		fmt.Fprintf(&text, "\nRequired: %s\n", strings.Join(slices.Sorted(maps.Keys(fields.required)), ", "))
	}
	if fields.variants {
		text.WriteString("Additional argument requirements depend on the variant.\n")
	} else {
		for k := range fields.required {
			delete(fields.properties, k)
		}
		if len(fields.properties) > 0 {
			fmt.Fprintf(&text, "Optional: %s\n", strings.Join(slices.Sorted(maps.Keys(fields.properties)), ", "))
		}
	}
	example := documentedExample(action, op.Example, schema)
	if len(example) == 0 && schema != nil {
		example = minimalExample(schema)
	} else if len(example) == 0 && action == "getTenantDetails" {
		example = json.RawMessage(`{}`)
	}
	if len(example) != 0 {
		fmt.Fprintf(&text, "\nExample:\n  %s\n", ExampleCommands(action, string(example), profileFlag))
	}
	if len(op.Schema) != 0 {
		fmt.Fprintf(&text, "\nFull argument schema (JSON):\n  datalens schema show %s%s\n", action, profileFlag)
	}
	return text.String(), nil
}

func profileOption(name string) string {
	if name == "" {
		return ""
	}
	return " --profile=" + name
}

func ExampleCommands(action, body, profileFlag string) string {
	command := "datalens rpc " + action
	if body == "{}" {
		return command + profileFlag
	}
	return shellExamples(command, body, profileFlag)
}

func posixExample(command, body, profileFlag string) string {
	return command + " '" + strings.ReplaceAll(body, "'", "'\\''") + "'" + profileFlag
}

type arguments struct {
	required, properties map[string]bool
	variants             bool
}

func permitsObjectType(schema *jsonschema.Schema) bool {
	if schema.Bool != nil {
		return *schema.Bool
	}
	if schema.Types != nil && !slices.Contains(schema.Types.ToStrings(), "object") {
		return false
	}
	isObject := func(value any) bool {
		_, ok := value.(map[string]any)
		return ok
	}
	return (schema.Const == nil || isObject(*schema.Const)) &&
		(schema.Enum == nil || slices.ContainsFunc(schema.Enum.Values, isObject))
}

func summarize(schema *jsonschema.Schema, visiting map[*jsonschema.Schema]bool) (arguments, bool) {
	if !permitsObjectType(schema) {
		return arguments{}, false
	}
	fields := arguments{required: map[string]bool{}, properties: map[string]bool{}}
	if visiting[schema] {
		return fields, true
	}
	visiting[schema] = true
	defer delete(visiting, schema)
	for _, key := range schema.Required {
		fields.required[key] = true
	}
	for key := range schema.Properties {
		fields.properties[key] = true
	}
	parts := schema.AllOf
	if schema.Ref != nil {
		parts = append(slices.Clip(parts), schema.Ref)
	}
	for _, part := range parts {
		child, ok := summarize(part, visiting)
		if !ok {
			return arguments{}, false
		}
		maps.Copy(fields.required, child.required)
		maps.Copy(fields.properties, child.properties)
		fields.variants = fields.variants || child.variants
	}
	for _, variants := range [][]*jsonschema.Schema{schema.OneOf, schema.AnyOf} {
		var common map[string]bool
		for _, variant := range variants {
			child, ok := summarize(variant, visiting)
			if !ok {
				continue
			}
			maps.Copy(fields.properties, child.properties)
			fields.variants = fields.variants || child.variants || common != nil
			if common == nil {
				common = child.required
			} else {
				maps.DeleteFunc(common, func(key string, _ bool) bool { return !child.required[key] })
			}
		}
		if len(variants) > 0 && common == nil {
			return arguments{}, false
		}
		maps.Copy(fields.required, common)
	}
	return fields, true
}

func (c *Catalog) argumentSchema(op operation) (json.RawMessage, error) {
	if len(op.Definitions) == 0 {
		return op.Schema, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(op.Schema, &fields); err != nil || fields == nil {
		return nil, fmt.Errorf("RPC schema with definitions must be an object")
	}
	defs := make(map[string]json.RawMessage, len(op.Definitions))
	if local, ok := fields["$defs"]; ok {
		if err := json.Unmarshal(local, &defs); err != nil || defs == nil {
			return nil, fmt.Errorf("RPC schema $defs must be an object")
		}
		delete(fields, "$defs")
	}
	for _, name := range op.Definitions {
		def, ok := c.Schemas[name]
		if !ok {
			return nil, fmt.Errorf("missing RPC schema definition %q", name)
		}
		if _, exists := defs[name]; exists {
			return nil, fmt.Errorf("conflicting RPC schema definition %q", name)
		}
		defs[name] = def
	}
	bundle, err := json.Marshal(map[string]any{"$defs": defs})
	if err != nil || len(fields) == 0 {
		return bundle, err
	}
	root, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	root[len(root)-1] = ','
	return append(root, bundle[1:]...), nil
}
