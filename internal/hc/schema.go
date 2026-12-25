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

// DefaultDenyMethods are denied, whatever else the operator denies, unless the
// operator enables them by name.
var DefaultDenyMethods = []string{"server.stop", "server.restart", "machine.add", "machine.rename", "machine.rm"}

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

	definitions := map[string]any{}
	for name, definition := range document.Components.Schemas {
		herdr.RewriteRefs(definition, componentPrefix, requestPrefix)
		definitions[name] = definition
	}
	variants := []any{}
	takesCaller := map[string]bool{}
	descriptions := map[string]string{}
	for _, method := range document.Methods {
		// Never offered, whatever the policy. The bridge makes the handshake and
		// reads the schema itself, and streams and pieced uploads need framed
		// mode, which it does not speak.
		switch method.Name {
		case "hello", "rpc.discover", "events.subscribe", "terminal.attach":
			continue
		}
		if strings.HasPrefix(method.Name, "terminal.put_") {
			continue
		}
		if method.Name == "machine.exec" {
			method.Description = strings.Replace(method.Description, "(base64)", "as text", 1) +
				" A stream that isn't UTF-8 comes back as stdout_base64 or stderr_base64 instead."
		}
		properties := map[string]any{}
		required := []string{}
		for _, param := range method.Params {
			if param.Name == "caller" {
				takesCaller[method.Name] = true
				continue
			}
			switch {
			case method.Name == "machine.exec" && param.Name == "input":
				param.Schema = map[string]any{"type": []string{"string", "null"}, "description": "Text for its stdin. Without it, stdin is closed."}
			case method.Name == "file.write" && param.Name == "data":
				param.Name = "text"
				param.Schema = map[string]any{"type": "string", "description": "The whole new content, as text."}
			case method.Name == "terminal.put" && param.Name == "data":
				properties["text"] = map[string]any{"type": []string{"string", "null"}, "description": "The content of a text file. Give exactly one of text or base64."}
				properties["base64"] = map[string]any{"type": []string{"string", "null"}, "description": "The content of a binary file, as base64 without line breaks. Give exactly one of text or base64."}
				continue
			}
			herdr.RewriteRefs(param.Schema, componentPrefix, requestPrefix)
			properties[param.Name] = param.Schema
			if param.Required {
				required = append(required, param.Name)
			}
		}
		if method.Name == "terminal.run" {
			properties["task"] = map[string]any{"type": []string{"string", "null"}, "description": "The agent's first message. A template on this machine gets it after its own text; any other program gets it once it reports it is ready within 60 s, and only without wait. For a template on another machine, put it in argv instead. Check first_message.sent in the result: true = typed, false = not typed, null = unknown, so read the screen before resending."}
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
		Protocol:     generation,
		Schemas:      map[string]json.RawMessage{"request": request},
		Digest:       fmt.Sprintf("sha256:%x", sha256.Sum256(data)),
		Descriptions: descriptions,
	}, takesCaller, nil
}
