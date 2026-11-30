package rpchelp

import (
	"bytes"
	"encoding/json"
	"maps"
	"math/big"
	"slices"
	"strings"
	"unicode"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

func documentedExample(action string, example json.RawMessage, schema *jsonschema.Schema) json.RawMessage {
	if len(example) == 0 {
		return nil
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(example))
	fields, ok := value.(map[string]any)
	if err != nil || !ok {
		return nil
	}
	normalizeAuditTimestamps(action, fields)
	if schema != nil && !acceptsExample(schema, fields) {
		return nil
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, example); err != nil {
		return nil
	}
	return compact.Bytes()
}

func acceptsExample(schema *jsonschema.Schema, value any) bool {
	return numbersRepresentable(value) && schema.Validate(value) == nil
}

func minimalExample(schema *jsonschema.Schema) json.RawMessage {
	return generateExample(schema, nil)
}

func generateExample(schema *jsonschema.Schema, documented json.RawMessage) json.RawMessage {
	value, ok := exampleValue(schema, "", 0, exampleScope{objectOnly: true, preferDocumented: len(documented) != 0})
	if !ok {
		return nil
	}
	data, _ := json.Marshal(value)
	return data
}

type exampleScope struct {
	properties       map[string]*jsonschema.Schema
	required         []string
	objectOnly       bool
	preferDocumented bool
}

func exampleValue(s *jsonschema.Schema, name string, depth int, scope exampleScope) (any, bool) {
	if depth > 32 || s == nil {
		return nil, false
	}
	if len(scope.properties) == 0 {
		scope.properties = s.Properties
	} else if len(s.Properties) > 0 {
		scope.properties = maps.Clone(scope.properties)
		maps.Copy(scope.properties, s.Properties)
	}
	required := append(slices.Clip(s.Required), scope.required...)
	object := make(map[string]any)
	if s.Ref != nil {
		scope.required = required
		value, ok := exampleValue(s.Ref, name, depth+1, scope)
		if ok && s.Validate(value) == nil {
			return value, true
		}
		if len(s.OneOf) == 0 && len(s.AnyOf) == 0 {
			return nil, false
		}
		if fields, isObject := value.(map[string]any); ok && isObject {
			maps.Copy(object, fields)
		}
		required = append(slices.Clip(required), s.Ref.Required...)
		if len(s.Ref.Properties) > 0 {
			properties := maps.Clone(s.Ref.Properties)
			maps.Copy(properties, scope.properties)
			scope.properties = properties
		}
	}
	scope.required = nil
	usable := func(value any) bool {
		_, object := value.(map[string]any)
		return (!scope.objectOnly || object) && acceptsExample(s, value)
	}
	if s.Const != nil {
		return *s.Const, usable(*s.Const)
	}
	if s.Enum != nil {
		for _, value := range s.Enum.Values {
			if usable(value) {
				return value, true
			}
		}
		return nil, false
	}
	if s.Default != nil {
		switch value := (*s.Default).(type) {
		case bool, string, json.Number:
			if usable(value) {
				return value, true
			}
		}
	}

	for _, part := range s.AllOf {
		value, ok := exampleValue(part, name, depth+1, scope)
		fields, obj := value.(map[string]any)
		if !ok || !obj {
			return nil, false
		}
		maps.Copy(object, fields)
	}
	variants := s.AnyOf
	if len(s.OneOf) > 0 {
		variants = s.OneOf
	}
	if len(variants) > 0 {
		scope.required = required
		var best any
		bestFields, bestSize := 0, 0
		for _, variant := range variants {
			value, ok := exampleValue(variant, name, depth+1, scope)
			if !ok {
				continue
			}
			if fields, obj := value.(map[string]any); obj && len(object) > 0 {
				merged := maps.Clone(object)
				maps.Copy(merged, fields)
				value = merged
			}
			data, _ := json.Marshal(value)
			fields := exampleFieldCount(value)
			if (bestSize == 0 || fields < bestFields || fields == bestFields && len(data) < bestSize) && s.Validate(value) == nil {
				best, bestFields, bestSize = value, fields, len(data)
			}
		}
		return best, bestSize != 0
	}

	for _, key := range required {
		if _, exists := object[key]; exists {
			continue
		}
		property := scope.properties[key]
		if property == nil {
			property, _ = s.AdditionalProperties.(*jsonschema.Schema)
		}
		if property == nil {
			object[key] = placeholder(key)
			continue
		}
		value, ok := exampleValue(property, key, depth+1, exampleScope{preferDocumented: scope.preferDocumented})
		if !ok {
			return nil, false
		}
		object[key] = value
	}

	if s.Types == nil || slices.Contains(s.Types.ToStrings(), "object") {
		if s.Validate(object) == nil {
			return object, true
		}
	}
	if scope.objectOnly || s.Types == nil {
		return nil, false
	}
	for _, typ := range s.Types.ToStrings() {
		var candidates []any
		switch typ {
		case "string":
			label := placeholder(name)
			if s.Format != nil {
				switch s.Format.Name {
				case "uuid":
					if !scope.preferDocumented {
						label = "00000000-0000-4000-8000-000000000000"
					}
				case "date":
					label = "2025-01-01"
				case "date-time":
					label = "2025-01-01T00:00:00Z"
				}
			}
			if s.MinLength != nil && len(label) < *s.MinLength && *s.MinLength <= 256 {
				label += strings.Repeat("x", *s.MinLength-len(label))
			}
			if s.MaxLength != nil && len(label) > *s.MaxLength {
				label = label[:*s.MaxLength]
			}
			candidates = []any{label, "example", "1"}
		case "array":
			if empty := []any{}; !strings.HasSuffix(name, "Ids") && s.Validate(empty) == nil {
				return empty, true
			}
			size := 1
			if s.MinItems != nil {
				size = max(size, *s.MinItems)
			}
			if size <= 32 {
				items := make([]any, 0, size)
				for i := range size {
					itemSchema := s.Items2020
					if i < len(s.PrefixItems) {
						itemSchema = s.PrefixItems[i]
					}
					item, ok := exampleValue(itemSchema, strings.TrimSuffix(name, "s"), depth+1, exampleScope{preferDocumented: scope.preferDocumented})
					if !ok {
						break
					}
					items = append(items, item)
				}
				candidates = append(candidates, items)
			}
			candidates = append(candidates, []any{})
		case "number", "integer":
			candidates = []any{1, 0}
			for _, bound := range []*big.Rat{s.Minimum, s.Maximum} {
				if bound != nil && bound.IsInt() {
					candidates = append(candidates, json.Number(bound.Num().String()))
				}
			}
		case "boolean":
			candidates = []any{false}
		}
		for _, candidate := range candidates {
			if s.Validate(candidate) == nil {
				return candidate, true
			}
		}
	}
	return nil, s.Validate(nil) == nil
}

func exampleFieldCount(value any) int {
	total := 0
	switch v := value.(type) {
	case map[string]any:
		total = len(v)
		for _, child := range v {
			total += exampleFieldCount(child)
		}
	case []any:
		for _, child := range v {
			total += exampleFieldCount(child)
		}
	}
	return total
}

func placeholder(s string) string {
	var b strings.Builder
	b.WriteString("your-")
	for i, r := range strings.ReplaceAll(s, "_", "-") {
		if unicode.IsUpper(r) && i > 0 {
			b.WriteByte('-')
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}
