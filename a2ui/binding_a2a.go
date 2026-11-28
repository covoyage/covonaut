package a2ui

import (
	"encoding/json"
	"fmt"

	"github.com/covoyage/covonaut/a2a"
)

// A2AExtensionURI identifies the A2UI extension to the A2A protocol. Agents that
// emit A2UI advertise this URI in their A2A AgentCard.
const A2AExtensionURI = "https://a2ui.org/specification/v0_9_1/a2ui-extension"

// EnvelopeToDataPart encodes an A2UI envelope as an A2A data part tagged with the
// A2UI media type. Each A2UI envelope maps to exactly one A2A message part.
func EnvelopeToDataPart(env Envelope) (a2a.Part, error) {
	if env.Version == "" {
		env.Version = Version
	}
	data, err := envelopeToMap(env)
	if err != nil {
		return a2a.Part{}, err
	}
	return a2a.Part{
		Type: a2a.PartTypeData,
		Data: &a2a.DataPart{MIMEType: MIMEType, Data: data},
	}, nil
}

// DataPartToEnvelope decodes an A2A data part back into an A2UI envelope. It
// returns ok=false for parts that are not A2UI data parts.
func DataPartToEnvelope(p a2a.Part) (env Envelope, ok bool, err error) {
	if p.Type != a2a.PartTypeData || p.Data == nil {
		return Envelope{}, false, nil
	}
	if p.Data.MIMEType != "" && p.Data.MIMEType != MIMEType {
		return Envelope{}, false, nil
	}
	raw, err := json.Marshal(p.Data.Data)
	if err != nil {
		return Envelope{}, false, err
	}
	parsed, err := ParseEnvelope(raw)
	if err != nil {
		// Not an A2UI envelope; treat as non-match rather than a hard error.
		return Envelope{}, false, nil
	}
	return parsed, true, nil
}

// EnvelopesToMessage packs a sequence of A2UI envelopes into a single A2A
// message, one part per envelope, attributed to the given role
// (a2a.RoleAgent for server-to-client streams).
func EnvelopesToMessage(role string, envs []Envelope) (a2a.Message, error) {
	parts := make([]a2a.Part, 0, len(envs))
	for i, env := range envs {
		part, err := EnvelopeToDataPart(env)
		if err != nil {
			return a2a.Message{}, fmt.Errorf("a2ui: encode envelope %d: %w", i, err)
		}
		parts = append(parts, part)
	}
	return a2a.Message{Role: role, Parts: parts}, nil
}

// MessageEnvelopes extracts every A2UI envelope carried by an A2A message,
// preserving order and skipping non-A2UI parts.
func MessageEnvelopes(m a2a.Message) ([]Envelope, error) {
	var out []Envelope
	for i, p := range m.Parts {
		env, ok, err := DataPartToEnvelope(p)
		if err != nil {
			return nil, fmt.Errorf("a2ui: decode part %d: %w", i, err)
		}
		if ok {
			out = append(out, env)
		}
	}
	return out, nil
}

func envelopeToMap(env Envelope) (map[string]any, error) {
	raw, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m) // always succeeds when json.Marshal succeeds
	return m, nil
}

// EnvelopeToV1Part encodes an A2UI envelope as an A2A 1.0 V1Part tagged with
// the A2UI media type.
func EnvelopeToV1Part(env Envelope) (a2a.V1Part, error) {
	if env.Version == "" {
		env.Version = Version
	}
	data, err := envelopeToMap(env)
	if err != nil {
		return a2a.V1Part{}, err
	}
	return a2a.NewV1DataPart(data, MIMEType), nil
}

// V1PartToEnvelope decodes an A2A 1.0 V1Part back into an A2UI envelope.
// Returns ok=false for parts that do not carry an A2UI envelope.
func V1PartToEnvelope(p a2a.V1Part) (Envelope, bool, error) {
	if p.Data == nil {
		return Envelope{}, false, nil
	}
	if p.MediaType != "" && p.MediaType != MIMEType {
		return Envelope{}, false, nil
	}
	raw, err := json.Marshal(p.Data)
	if err != nil {
		return Envelope{}, false, err
	}
	parsed, err := ParseEnvelope(raw)
	if err != nil {
		return Envelope{}, false, nil
	}
	return parsed, true, nil
}

// EnvelopesToV1Message packs A2UI envelopes into an A2A 1.0 V1Message, one
// V1Part per envelope.
func EnvelopesToV1Message(messageID, role string, envs []Envelope) (a2a.V1Message, error) {
	parts := make([]a2a.V1Part, 0, len(envs))
	for i, env := range envs {
		part, err := EnvelopeToV1Part(env)
		if err != nil {
			return a2a.V1Message{}, fmt.Errorf("a2ui: encode v1 envelope %d: %w", i, err)
		}
		parts = append(parts, part)
	}
	return a2a.V1Message{MessageID: messageID, Role: role, Parts: parts}, nil
}

// V1MessageEnvelopes extracts every A2UI envelope from an A2A 1.0 V1Message,
// preserving order and skipping non-A2UI parts.
func V1MessageEnvelopes(m a2a.V1Message) ([]Envelope, error) {
	var out []Envelope
	for i, p := range m.Parts {
		env, ok, err := V1PartToEnvelope(p)
		if err != nil {
			return nil, fmt.Errorf("a2ui: decode v1 part %d: %w", i, err)
		}
		if ok {
			out = append(out, env)
		}
	}
	return out, nil
}

// ClientMessageToDataPart encodes a client-to-server A2UI message (action or
// error) as a legacy A2A data part.
func ClientMessageToDataPart(cm ClientMessage) (a2a.Part, error) {
	data, err := clientMessageToMap(cm)
	if err != nil {
		return a2a.Part{}, err
	}
	return a2a.Part{
		Type: a2a.PartTypeData,
		Data: &a2a.DataPart{MIMEType: MIMEType, Data: data},
	}, nil
}

// DataPartToClientMessage decodes a legacy A2A data part into a ClientMessage.
func DataPartToClientMessage(p a2a.Part) (ClientMessage, bool, error) {
	if p.Type != a2a.PartTypeData || p.Data == nil {
		return ClientMessage{}, false, nil
	}
	if p.Data.MIMEType != "" && p.Data.MIMEType != MIMEType {
		return ClientMessage{}, false, nil
	}
	return decodeClientMessageAny(p.Data.Data)
}

// ClientMessageToV1Part encodes a client-to-server A2UI message as an A2A 1.0
// V1Part.
func ClientMessageToV1Part(cm ClientMessage) (a2a.V1Part, error) {
	data, err := clientMessageToMap(cm)
	if err != nil {
		return a2a.V1Part{}, err
	}
	return a2a.NewV1DataPart(data, MIMEType), nil
}

// V1PartToClientMessage decodes an A2A 1.0 V1Part into a ClientMessage.
func V1PartToClientMessage(p a2a.V1Part) (ClientMessage, bool, error) {
	if p.Data == nil {
		return ClientMessage{}, false, nil
	}
	if p.MediaType != "" && p.MediaType != MIMEType {
		return ClientMessage{}, false, nil
	}
	return decodeClientMessageAny(p.Data)
}

func clientMessageToMap(cm ClientMessage) (map[string]any, error) {
	if (cm.Action == nil) == (cm.Error == nil) {
		return nil, fmt.Errorf("a2ui: client message must have exactly one of action or error")
	}
	raw, err := json.Marshal(cm)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return m, nil
}

func decodeClientMessageAny(v any) (ClientMessage, bool, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return ClientMessage{}, false, err
	}
	var cm ClientMessage
	if err := json.Unmarshal(raw, &cm); err != nil {
		return ClientMessage{}, false, nil
	}
	if (cm.Action == nil) == (cm.Error == nil) {
		return ClientMessage{}, false, nil
	}
	return cm, true, nil
}

// SetClientCapabilitiesMetadata attaches A2UI client capabilities to a
// transport metadata map (creating the map if nil).
func SetClientCapabilitiesMetadata(meta map[string]any, caps ClientCapabilities) map[string]any {
	if meta == nil {
		meta = make(map[string]any)
	}
	meta[MetadataClientCapabilities] = caps
	return meta
}

// ClientCapabilitiesFromMetadata extracts A2UI client capabilities from a
// transport metadata map.
func ClientCapabilitiesFromMetadata(meta map[string]any) (ClientCapabilities, bool, error) {
	if meta == nil {
		return ClientCapabilities{}, false, nil
	}
	rawVal, ok := meta[MetadataClientCapabilities]
	if !ok {
		return ClientCapabilities{}, false, nil
	}
	raw, err := json.Marshal(rawVal)
	if err != nil {
		return ClientCapabilities{}, false, err
	}
	var caps ClientCapabilities
	if err := json.Unmarshal(raw, &caps); err != nil {
		return ClientCapabilities{}, false, err
	}
	return caps, true, nil
}

// SetClientDataModelMetadata attaches A2UI client data models to a transport
// metadata map (creating the map if nil).
func SetClientDataModelMetadata(meta map[string]any, payload ClientDataModelPayload) map[string]any {
	if meta == nil {
		meta = make(map[string]any)
	}
	meta[MetadataClientDataModel] = payload
	return meta
}

// ClientDataModelFromMetadata extracts A2UI client data models from a
// transport metadata map.
func ClientDataModelFromMetadata(meta map[string]any) (ClientDataModelPayload, bool, error) {
	if meta == nil {
		return ClientDataModelPayload{}, false, nil
	}
	rawVal, ok := meta[MetadataClientDataModel]
	if !ok {
		return ClientDataModelPayload{}, false, nil
	}
	raw, err := json.Marshal(rawVal)
	if err != nil {
		return ClientDataModelPayload{}, false, err
	}
	var payload ClientDataModelPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ClientDataModelPayload{}, false, err
	}
	return payload, true, nil
}
