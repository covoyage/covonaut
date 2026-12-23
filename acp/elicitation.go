package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/mail"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

type formUnavailable struct{}

func (formUnavailable) Error() string                { return "client does not support form elicitation" }
func (formUnavailable) ElicitationUnavailable() bool { return true }

type enumOption struct {
	Const       string `json:"const"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
}

func (option *enumOption) UnmarshalJSON(raw []byte) error {
	var value struct {
		Const       *string `json:"const"`
		Title       string  `json:"title,omitempty"`
		Description string  `json:"description,omitempty"`
	}
	if err := decodeForm(raw, &value); err != nil {
		return err
	}
	if value.Const == nil {
		return fmt.Errorf("form enum option requires a string const")
	}
	*option = enumOption{Const: *value.Const, Title: value.Title, Description: value.Description}
	return nil
}

type enumItems struct {
	Type  string       `json:"type,omitempty"`
	Enum  []string     `json:"enum,omitempty"`
	AnyOf []enumOption `json:"anyOf,omitempty"`
}

type formProperty struct {
	Type        string          `json:"type"`
	Title       string          `json:"title,omitempty"`
	Description string          `json:"description,omitempty"`
	Default     json.RawMessage `json:"default,omitempty"`
	Enum        []string        `json:"enum,omitempty"`
	EnumNames   []string        `json:"enumNames,omitempty"`
	OneOf       []enumOption    `json:"oneOf,omitempty"`
	Items       *enumItems      `json:"items,omitempty"`
	MinItems    *int            `json:"minItems,omitempty"`
	MaxItems    *int            `json:"maxItems,omitempty"`
	MinLength   *int            `json:"minLength,omitempty"`
	MaxLength   *int            `json:"maxLength,omitempty"`
	Pattern     string          `json:"pattern,omitempty"`
	Format      string          `json:"format,omitempty"`
	Minimum     *float64        `json:"minimum,omitempty"`
	Maximum     *float64        `json:"maximum,omitempty"`
}

type formSchema struct {
	Type       string                  `json:"type"`
	Properties map[string]formProperty `json:"properties"`
	Required   []string                `json:"required,omitempty"`
}

var credentialField = regexp.MustCompile(`(?i)password|passphrase|secret|token|api[_ -]?key|credential|private[_ -]?key|recovery[_ -]?code|payment|credit[_ -]?card|\x{5bc6}\x{7801}|\x{53e3}\x{4ee4}|\x{5bc6}\x{94a5}|\x{4ee4}\x{724c}|\x{51ed}\x{8bc1}|\x{9a8c}\x{8bc1}\x{7801}|\x{652f}\x{4ed8}`)

func decodeForm(raw json.RawMessage, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("expected a single JSON value")
	}
	return nil
}

func (s *Server) supportsFormElicitation() bool {
	s.clientCapsMu.RLock()
	defer s.clientCapsMu.RUnlock()
	return s.clientCaps != nil && s.clientCaps.Elicitation != nil && s.clientCaps.Elicitation.Form != nil
}

func (s *Server) requestForm(ctx context.Context, sessionID, toolCallID, message string, rawSchema json.RawMessage) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var schema formSchema
	if err := decodeForm(rawSchema, &schema); err != nil {
		return nil, fmt.Errorf("invalid form schema: %w", err)
	}
	if strings.TrimSpace(message) == "" {
		return nil, fmt.Errorf("form elicitation requires a non-sensitive question")
	}
	if err := schema.validate(); err != nil {
		return nil, err
	}
	if credentialField.MatchString(message) && schema.canCollectFreeInput() {
		return nil, fmt.Errorf("form elicitation requires a non-sensitive question")
	}
	if !s.supportsFormElicitation() {
		return nil, formUnavailable{}
	}
	raw, err := s.sendRequestContext(ctx, "elicitation/create", CreateElicitationParams{
		SessionID: sessionID, ToolCallID: toolCallID, Mode: "form", Message: message, RequestedSchema: rawSchema,
	}, 0)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var result CreateElicitationResult
	if err := decodeForm(raw, &result); err != nil {
		return nil, fmt.Errorf("invalid elicitation response: %w", err)
	}
	switch result.Action {
	case "accept":
		content := result.Content
		if len(content) == 0 || bytes.Equal(bytes.TrimSpace(content), []byte("null")) {
			content = json.RawMessage(`{}`)
		}
		if err := schema.validateAnswer(content); err != nil {
			return nil, fmt.Errorf("invalid elicitation answer: %w", err)
		}
	case "decline", "cancel":
		result.Content = nil
	default:
		return nil, fmt.Errorf("invalid elicitation action %q", result.Action)
	}
	return json.Marshal(result)
}

func (property formProperty) isClosedChoice() bool {
	if property.Type == "boolean" {
		return true
	}
	if property.Type == "string" && (len(property.Enum) > 0 || len(property.OneOf) > 0) {
		return true
	}
	if property.Type == "array" && property.Items != nil && (len(property.Items.Enum) > 0 || len(property.Items.AnyOf) > 0) {
		return true
	}
	return false
}

func (schema formSchema) canCollectFreeInput() bool {
	for _, property := range schema.Properties {
		if !property.isClosedChoice() {
			return true
		}
	}
	return false
}

func (schema formSchema) validate() error {
	if schema.Type != "object" || schema.Properties == nil {
		return fmt.Errorf("form schema must be a flat object")
	}
	for _, name := range schema.Required {
		if _, ok := schema.Properties[name]; !ok {
			return fmt.Errorf("required form property %q is undeclared", name)
		}
	}
	for name, property := range schema.Properties {
		// Closed choices and booleans can only return pre-declared constants,
		// never user-typed secrets, so only free-input fields fail the
		// credential-wording guard.
		if !property.isClosedChoice() && credentialField.MatchString(name+" "+property.Title+" "+property.Description) {
			return fmt.Errorf("form cannot request credential-like information")
		}
		if !slices.Contains([]string{"string", "boolean", "number", "integer", "array"}, property.Type) {
			return fmt.Errorf("unsupported form property type %q", property.Type)
		}
		if property.Type != "string" && (len(property.Enum) > 0 || len(property.OneOf) > 0 || property.MinLength != nil ||
			property.MaxLength != nil || property.Pattern != "" || property.Format != "" || len(property.EnumNames) > 0) {
			return fmt.Errorf("non-string form property has string constraints")
		}
		if property.Type != "array" && (property.Items != nil || property.MinItems != nil || property.MaxItems != nil) {
			return fmt.Errorf("non-array form property has array constraints")
		}
		if property.Type != "number" && property.Type != "integer" && (property.Minimum != nil || property.Maximum != nil) {
			return fmt.Errorf("non-numeric form property has numeric constraints")
		}
		if len(property.Enum) > 0 && len(property.OneOf) > 0 ||
			len(property.EnumNames) > 0 && len(property.EnumNames) != len(property.Enum) {
			return fmt.Errorf("invalid form enum declaration")
		}
		seen := map[string]bool{}
		values := append([]string{}, property.Enum...)
		for _, option := range append(append([]enumOption{}, property.OneOf...), property.itemOptions()...) {
			values = append(values, option.Const)
		}
		for _, value := range values {
			if seen[value] {
				return fmt.Errorf("duplicate form enum value")
			}
			seen[value] = true
		}
		if property.Type == "array" && (property.Items == nil || property.Items.Type != "" && property.Items.Type != "string" ||
			len(property.Items.Enum) == 0 && len(property.Items.AnyOf) == 0 ||
			len(property.Items.Enum) > 0 && len(property.Items.AnyOf) > 0) {
			return fmt.Errorf("form arrays require string enum items")
		}
		for _, bounds := range [][2]*int{{property.MinLength, property.MaxLength}, {property.MinItems, property.MaxItems}} {
			if bounds[0] != nil && *bounds[0] < 0 || bounds[1] != nil && *bounds[1] < 0 ||
				bounds[0] != nil && bounds[1] != nil && *bounds[0] > *bounds[1] {
				return fmt.Errorf("invalid form size bounds")
			}
		}
		if property.Minimum != nil && property.Maximum != nil && *property.Minimum > *property.Maximum {
			return fmt.Errorf("invalid form numeric bounds")
		}
		if property.Pattern != "" {
			if _, err := regexp.Compile(property.Pattern); err != nil {
				return fmt.Errorf("unsupported form pattern: %w", err)
			}
		}
		if property.Format != "" && !slices.Contains([]string{"email", "uri", "date", "date-time"}, property.Format) {
			return fmt.Errorf("unsupported form string format %q", property.Format)
		}
		if len(property.Default) > 0 {
			var value any
			if err := json.Unmarshal(property.Default, &value); err != nil {
				return err
			}
			if err := property.validateValue(value); err != nil {
				return fmt.Errorf("invalid default for form property %q: %w", name, err)
			}
		}
	}
	return nil
}

func (property formProperty) itemOptions() []enumOption {
	if property.Items != nil {
		options := append([]enumOption{}, property.Items.AnyOf...)
		for _, value := range property.Items.Enum {
			options = append(options, enumOption{Const: value})
		}
		return options
	}
	return nil
}

func (schema formSchema) validateAnswer(raw json.RawMessage) error {
	var answer map[string]any
	if err := json.Unmarshal(raw, &answer); err != nil || answer == nil {
		return fmt.Errorf("form answer must be an object")
	}
	for _, name := range schema.Required {
		if _, ok := answer[name]; !ok {
			return fmt.Errorf("required form property %q is missing", name)
		}
	}
	for name, value := range answer {
		property, ok := schema.Properties[name]
		if !ok {
			return fmt.Errorf("undeclared form answer %q", name)
		}
		if err := property.validateValue(value); err != nil {
			return fmt.Errorf("form property %q: %w", name, err)
		}
	}
	return nil
}

func (property formProperty) validateValue(value any) error {
	switch property.Type {
	case "string":
		text, ok := value.(string)
		if !ok {
			return fmt.Errorf("expected string")
		}
		if len(property.Enum) > 0 && !slices.Contains(property.Enum, text) {
			return fmt.Errorf("answer is not an enum choice")
		}
		if len(property.OneOf) > 0 && !slices.ContainsFunc(property.OneOf, func(option enumOption) bool { return option.Const == text }) {
			return fmt.Errorf("answer is not a labeled enum choice")
		}
		length := utf8.RuneCountInString(text)
		if property.MinLength != nil && length < *property.MinLength || property.MaxLength != nil && length > *property.MaxLength {
			return fmt.Errorf("string length is outside form bounds")
		}
		if property.Pattern != "" {
			pattern, err := regexp.Compile(property.Pattern)
			if err != nil {
				return err
			}
			if !pattern.MatchString(text) {
				return fmt.Errorf("string does not match form pattern")
			}
		}
		switch property.Format {
		case "email":
			address, err := mail.ParseAddress(text)
			if err != nil || address.Address != text {
				return fmt.Errorf("invalid email")
			}
		case "uri":
			address, err := url.ParseRequestURI(text)
			if err != nil || address.Scheme == "" {
				return fmt.Errorf("invalid URI")
			}
			switch strings.ToLower(address.Scheme) {
			case "http", "https":
			default:
				return fmt.Errorf("invalid URI scheme: %s", address.Scheme)
			}
		case "date", "date-time":
			layout := time.DateOnly
			if property.Format == "date-time" {
				layout = time.RFC3339
			}
			if _, err := time.Parse(layout, text); err != nil {
				return fmt.Errorf("invalid %s", property.Format)
			}
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("expected boolean")
		}
	case "number", "integer":
		number, ok := value.(float64)
		if !ok || property.Type == "integer" && number != math.Trunc(number) {
			return fmt.Errorf("expected %s", property.Type)
		}
		if property.Minimum != nil && number < *property.Minimum || property.Maximum != nil && number > *property.Maximum {
			return fmt.Errorf("number is outside form bounds")
		}
	case "array":
		values, ok := value.([]any)
		if !ok {
			return fmt.Errorf("expected string enum array")
		}
		if property.MinItems != nil && len(values) < *property.MinItems || property.MaxItems != nil && len(values) > *property.MaxItems {
			return fmt.Errorf("array size is outside form bounds")
		}
		seen := map[string]bool{}
		for _, item := range values {
			text, ok := item.(string)
			if !ok || !slices.ContainsFunc(property.itemOptions(), func(option enumOption) bool { return option.Const == text }) || seen[text] {
				return fmt.Errorf("invalid or duplicate array choice")
			}
			seen[text] = true
		}
	default:
		return fmt.Errorf("unsupported form value type")
	}
	return nil
}
