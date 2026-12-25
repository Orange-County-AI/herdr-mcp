// Package hc bridges herdr-core (hc): its schema, socket rules and JSON-RPC
// client. Admission, filtering and tool registration stay with the classic code.
package hc

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/execution-associates/herdr-mcp/internal/herdr"
)

// DefaultDenyMethods are left out unless the operator sets their own policy.
const DefaultDenyMethods = "hello,rpc.discover,server.stop,server.restart,machine.add,machine.rename,machine.rm"

const (
	componentPrefix = "#/components/schemas/"
	requestPrefix   = "#/schemas/request/$defs/"
)

// LoadSchema asks the hc binary for its schema. takesCaller names the methods
// whose "caller" parameter the bridge owns.
func LoadSchema(ctx context.Context, binary string) (schema *herdr.Schema, takesCaller map[string]bool, err error) {
	output, err := herdr.RunSchema(ctx, binary, "schema")
	if err != nil {
		return nil, nil, err
	}
	return parseSchema(output)
}

// parseSchema rewrites hc's OpenRPC document into the request shape
// herdr.Schema reads, so both backends share one tool generator.
func parseSchema(data []byte) (*herdr.Schema, map[string]bool, error) {
	var document struct {
		Methods []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Params      []struct {
				Name     string `json:"name"`
				Required bool   `json:"required"`
				Schema   any    `json:"schema"`
			} `json:"params"`
		} `json:"methods"`
		Components struct {
			Schemas map[string]any `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		return nil, nil, fmt.Errorf("decode hc schema: %w", err)
	}
	if len(document.Methods) == 0 {
		return nil, nil, fmt.Errorf("hc schema listed no methods; check which hc is on PATH")
	}

	definitions := map[string]any{}
	for name, definition := range document.Components.Schemas {
		rewriteRefs(definition)
		definitions[name] = definition
	}
	variants := []any{}
	takesCaller := map[string]bool{}
	descriptions := map[string]string{}
	for _, method := range document.Methods {
		// Streams and pieced uploads need framed mode, which the bridge does
		// not speak, so no deny list can bring them back.
		if method.Name == "events.subscribe" || method.Name == "terminal.attach" || strings.HasPrefix(method.Name, "terminal.put_") {
			continue
		}
		properties := map[string]any{}
		required := []string{}
		for _, param := range method.Params {
			if param.Name == "caller" {
				takesCaller[method.Name] = true
				continue
			}
			rewriteRefs(param.Schema)
			properties[param.Name] = param.Schema
			if param.Required {
				required = append(required, param.Name)
			}
		}
		input := map[string]any{"type": "object", "properties": properties}
		if len(required) > 0 {
			input["required"] = required
		}
		// The dot keeps these apart from component names, which have none.
		name := "params." + method.Name
		definitions[name] = input
		variants = append(variants, map[string]any{"properties": map[string]any{
			"method": map[string]any{"const": method.Name},
			"params": map[string]any{"$ref": requestPrefix + name},
		}})
		descriptions[method.Name] = method.Description
	}

	request, err := json.Marshal(map[string]any{"oneOf": variants, "$defs": definitions})
	if err != nil {
		return nil, nil, fmt.Errorf("encode hc schema: %w", err)
	}
	return &herdr.Schema{
		Protocol:      generation,
		SchemaVersion: 1,
		Schemas:       map[string]json.RawMessage{"request": request},
		Digest:        fmt.Sprintf("sha256:%x", sha256.Sum256(data)),
		Descriptions:  descriptions,
	}, takesCaller, nil
}

func rewriteRefs(value any) {
	switch typed := value.(type) {
	case map[string]any:
		if ref, ok := typed["$ref"].(string); ok && strings.HasPrefix(ref, componentPrefix) {
			typed["$ref"] = requestPrefix + strings.TrimPrefix(ref, componentPrefix)
		}
		for _, child := range typed {
			rewriteRefs(child)
		}
	case []any:
		for _, child := range typed {
			rewriteRefs(child)
		}
	}
}
