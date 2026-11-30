package rpchelp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"mime"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

type apiExample struct {
	Ref   string `json:"$ref"`
	Value json.RawMessage
}

type apiMedia struct {
	Schema   json.RawMessage
	Example  json.RawMessage
	Examples map[string]json.RawMessage
}

type apiRequestBody struct {
	Ref     string `json:"$ref"`
	Content map[string]apiMedia
}

type apiPathItem struct {
	Ref  string `json:"$ref"`
	Post *apiOperation
}

func (p apiPathItem) inherited() string {
	if p.Post != nil {
		return ""
	}
	return p.Ref
}

type apiOperation struct {
	Description string
	Summary     string
	RequestBody apiRequestBody
}

type openAPIDocument struct {
	OpenAPI    string
	Info       struct{ Version string }
	Paths      map[string]json.RawMessage
	Components struct {
		Schemas       map[string]json.RawMessage
		RequestBodies map[string]json.RawMessage
		PathItems     map[string]json.RawMessage
		Examples      map[string]json.RawMessage
	}
}

func ParseOpenAPI(data []byte, version string) (*Catalog, error) {
	var doc openAPIDocument
	if !utf8.Valid(data) || json.Unmarshal(data, &doc) != nil {
		return nil, errors.New("expected a UTF-8 OpenAPI JSON document")
	}
	if !strings.HasPrefix(doc.OpenAPI, "3.1.") || doc.Info.Version != version {
		return nil, fmt.Errorf("expected OpenAPI 3.1 for DataLens API v%s", version)
	}
	c := &Catalog{Actions: make(map[string]operation), Schemas: make(map[string]json.RawMessage)}
	deps := make(map[string][]string)
	usedSchemas := make(map[string]json.RawMessage)
	for path, raw := range doc.Paths {
		action, rpc := strings.CutPrefix(path, "/rpc/")
		if !rpc || api.ValidateAction(action) != nil {
			continue
		}
		var route apiPathItem
		if json.Unmarshal(raw, &route) != nil {
			continue
		}
		route, err := resolveReferences(route, doc.Components.PathItems, "pathItems", apiPathItem.inherited)
		if err != nil || route.Post == nil {
			continue
		}
		op, err := doc.operation(action, route.Post, c, deps)
		if err != nil {
			continue
		}
		c.Actions[action] = op
		for _, name := range op.Definitions {
			usedSchemas[name] = c.Schemas[name]
		}
	}
	if len(c.Actions) == 0 {
		return nil, errors.New("OpenAPI document has no supported DataLens RPC actions")
	}
	c.Schemas = usedSchemas
	return c, nil
}

var (
	escapePointerToken   = strings.NewReplacer("~", "~0", "/", "~1")
	unescapePointerToken = strings.NewReplacer("~1", "/", "~0", "~")
)

func localComponent[T any](items map[string]json.RawMessage, section, ref string) (T, error) {
	var value T
	name, ok := strings.CutPrefix(ref, "#/components/"+section+"/")
	name = unescapePointerToken.Replace(name)
	item, found := items[name]
	if !ok || !found {
		return value, fmt.Errorf("unresolved %s reference %q", section, ref)
	}
	err := json.Unmarshal(item, &value)
	return value, err
}

func resolveReferences[T any](value T, items map[string]json.RawMessage, section string, refOf func(T) string) (T, error) {
	seen := make(map[string]bool)
	for ref := refOf(value); ref != ""; ref = refOf(value) {
		if seen[ref] {
			return value, fmt.Errorf("cyclic %s reference %q", section, ref)
		}
		seen[ref] = true
		var err error
		value, err = localComponent[T](items, section, ref)
		if err != nil {
			return value, err
		}
	}
	return value, nil
}

func (body apiRequestBody) jsonMedia() apiMedia {
	if media, ok := body.Content["application/json"]; ok {
		return media
	}
	bestType, bestParams := -1, 0
	var best apiMedia
	for _, name := range slices.Sorted(maps.Keys(body.Content)) {
		mediaType, params, err := mime.ParseMediaType(name)
		if err != nil || len(params) > 1 || len(params) == 1 && !strings.EqualFold(params["charset"], "utf-8") {
			continue
		}
		rank := slices.Index([]string{"*/*", "application/*", "application/json"}, mediaType)
		if rank > bestType || rank == bestType && len(params) < bestParams {
			bestType, bestParams, best = rank, len(params), body.Content[name]
		}
	}
	return best
}

func (doc *openAPIDocument) operation(action string, post *apiOperation, c *Catalog, deps map[string][]string) (operation, error) {
	op := operation{Description: post.Description}
	if op.Description == "" {
		op.Description = post.Summary
	}
	body, err := resolveReferences(post.RequestBody, doc.Components.RequestBodies, "requestBodies", func(body apiRequestBody) string { return body.Ref })
	if err != nil {
		return op, err
	}
	media := body.jsonMedia()
	schema := media.Schema
	var root map[string]json.RawMessage
	if len(schema) > 0 && schema[0] == '{' {
		if err := json.Unmarshal(schema, &root); err != nil {
			return op, err
		}
		if len(root) == 1 && root["$ref"] != nil {
			var ref string
			if err := json.Unmarshal(root["$ref"], &ref); err != nil {
				return op, err
			}
			var err error
			schema, err = localComponent[json.RawMessage](doc.Components.Schemas, "schemas", ref)
			if err != nil {
				return op, err
			}
			root = nil
			if schema[0] == '{' {
				if err := json.Unmarshal(schema, &root); err != nil {
					return op, err
				}
			}
		}
	}
	if len(schema) == 0 {
		op.Example = doc.example(action, media, root, nil)
		return op, nil
	}

	var pending []string
	op.Schema, pending, err = doc.rewriteSchema(schema, "")
	if err != nil {
		return op, err
	}
	seen := map[string]bool{}
	for len(pending) > 0 {
		name := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if seen[name] {
			continue
		}
		seen[name] = true
		if c.Schemas[name] == nil {
			source, ok := doc.Components.Schemas[name]
			if !ok {
				return op, fmt.Errorf("missing schema component %q", name)
			}
			c.Schemas[name], deps[name], err = doc.rewriteSchema(source, name)
			if err != nil {
				return op, err
			}
		}
		pending = append(pending, deps[name]...)
	}
	op.Definitions = slices.Sorted(maps.Keys(seen))
	compiled, err := c.compileOperation(op)
	if err != nil {
		return op, err
	}
	op.Example = doc.example(action, media, root, compiled)
	return op, nil
}

func (doc *openAPIDocument) example(action string, media apiMedia, root map[string]json.RawMessage, schema *jsonschema.Schema) json.RawMessage {
	candidates := []json.RawMessage{media.Example}
	for _, name := range slices.Sorted(maps.Keys(media.Examples)) {
		var example apiExample
		if err := json.Unmarshal(media.Examples[name], &example); err != nil {
			continue
		}
		example, err := resolveReferences(example, doc.Components.Examples, "examples", func(e apiExample) string { return e.Ref })
		if err == nil {
			candidates = append(candidates, example.Value)
		}
	}
	resource := root
	seen := make(map[*jsonschema.Schema]bool)
	for current := schema; current != nil && !seen[current]; current = current.Ref {
		seen[current] = true
		candidates = append(candidates, root["example"])
		var examples []json.RawMessage
		if json.Unmarshal(root["examples"], &examples) == nil {
			candidates = append(candidates, examples...)
		}
		var ref string
		if current.Ref == nil || json.Unmarshal(root["$ref"], &ref) != nil {
			break
		}
		if pointer, ok := strings.CutPrefix(ref, "#/$defs/"); ok {
			root, resource = schemaAtPointer(resource, pointer)
		} else {
			var err error
			root, err = localComponent[map[string]json.RawMessage](doc.Components.Schemas, "schemas", ref)
			if err != nil {
				break
			}
			resource = root
		}
	}
	for _, candidate := range candidates {
		if example := documentedExample(action, candidate, schema); example != nil {
			return example
		}
	}
	return nil
}

func schemaAtPointer(resource map[string]json.RawMessage, pointer string) (map[string]json.RawMessage, map[string]json.RawMessage) {
	decoded, err := url.PathUnescape(pointer)
	if err != nil {
		return nil, nil
	}
	raw := resource["$defs"]
	for token := range strings.SplitSeq(decoded, "/") {
		if len(raw) == 0 {
			return nil, nil
		}
		if raw[0] == '[' {
			var items []json.RawMessage
			index, err := strconv.Atoi(token)
			if err != nil || json.Unmarshal(raw, &items) != nil || index < 0 || index >= len(items) {
				return nil, nil
			}
			raw = items[index]
		} else {
			var fields map[string]json.RawMessage
			if json.Unmarshal(raw, &fields) != nil {
				return nil, nil
			}
			raw = fields[unescapePointerToken.Replace(token)]
		}
		var fields map[string]json.RawMessage
		var id string
		if json.Unmarshal(raw, &fields) == nil && json.Unmarshal(fields["$id"], &id) == nil && id != "" {
			resource = fields
		}
	}
	var target map[string]json.RawMessage
	if json.Unmarshal(raw, &target) != nil {
		return nil, nil
	}
	return target, resource
}

func (doc *openAPIDocument) rewriteSchema(raw json.RawMessage, component string) (json.RawMessage, []string, error) {
	var schema any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&schema); err != nil {
		return nil, nil, err
	}

	var refs []string
	rewriteRef := func(value any, resource map[string]any, prefix string) (string, error) {
		ref, _ := value.(string)
		if pointer, ok := strings.CutPrefix(ref, "#/$defs/"); ok {
			decoded, err := url.PathUnescape(pointer)
			key, _, _ := strings.Cut(decoded, "/")
			defs, _ := resource["$defs"].(map[string]any)
			if _, found := defs[unescapePointerToken.Replace(key)]; err != nil || !found {
				return "", fmt.Errorf("unresolved local definition %q", ref)
			}
			return "#" + prefix + ref[1:], nil
		}
		key, ok := strings.CutPrefix(ref, "#/components/schemas/")
		resourceID, _ := resource["$id"].(string)
		if resourceID != "" || !ok || key == "" || strings.Contains(key, "/") {
			return "", fmt.Errorf("unsupported schema reference %q", ref)
		}
		refs = append(refs, unescapePointerToken.Replace(key))
		return "#/$defs/" + key, nil
	}
	var walk func(any, map[string]any, string) error
	walk = func(node any, resource map[string]any, prefix string) error {
		switch node := node.(type) {
		case []any:
			for _, child := range node {
				if err := walk(child, resource, prefix); err != nil {
					return err
				}
			}
		case map[string]any:
			if id, _ := node["$id"].(string); id != "" {
				resource = node
				prefix = ""
			}
			props, object := node["properties"].(map[string]any)
			if node["additionalProperties"] == false && object && len(props) == 0 && node["discriminator"] != nil && node["oneOf"] != nil {
				// DataLens connection wrappers declare their properties inside the selected variant.
				delete(node, "additionalProperties")
				node["unevaluatedProperties"] = false
			}
			for key, val := range node {
				switch key {
				case "$ref":
					ref, err := rewriteRef(val, resource, prefix)
					if err != nil {
						return err
					}
					node[key] = ref
				case "discriminator":
					discriminator, _ := val.(map[string]any)
					mapping, _ := discriminator["mapping"].(map[string]any)
					for variant, value := range mapping {
						if name, ok := value.(string); ok && doc.Components.Schemas[name] != nil {
							value = "#/components/schemas/" + escapePointerToken.Replace(name)
						}
						ref, err := rewriteRef(value, resource, prefix)
						if err != nil {
							return err
						}
						mapping[variant] = ref
					}
				case "properties", "patternProperties", "$defs", "dependentSchemas":
					children, _ := val.(map[string]any)
					for _, child := range children {
						if err := walk(child, resource, prefix); err != nil {
							return err
						}
					}
				case "default", "enum", "const", "examples", "example":
				default:
					if err := walk(val, resource, prefix); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	root, _ := schema.(map[string]any)
	prefix := ""
	if component != "" {
		token := escapePointerToken.Replace(component)
		prefix = (&url.URL{Fragment: "/$defs/" + token}).EscapedFragment()
	}
	if err := walk(schema, root, prefix); err != nil {
		return nil, nil, err
	}
	data, err := json.Marshal(schema)
	return data, refs, err
}

func compileOpenAPIPattern(pattern string) (jsonschema.Regexp, error) {
	// Cloud uses ECMAScript whitespace and Unicode escapes to require a nonblank subscription prompt.
	if pattern == `[^\s\u001c-\u001f\u0085]|\ufeff` {
		return regexp.Compile(`[^\p{Z}\x09-\x0D\x1C-\x1F\x85]`)
	}
	return regexp.Compile(pattern)
}
