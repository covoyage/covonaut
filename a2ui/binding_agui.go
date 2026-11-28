package a2ui

import (
	"encoding/json"

	"github.com/covoyage/covonaut/agui"
)

// AGUIEventName is the name used for AG-UI custom events that carry A2UI
// envelopes. The A2UI binding rides on AG-UI's CUSTOM event channel, with the
// envelope placed in the event value.
const AGUIEventName = "a2ui"

// ToCustomEvent wraps an A2UI envelope in an AG-UI custom event so it can be
// streamed over an AG-UI transport.
func ToCustomEvent(env Envelope) agui.CustomEvent {
	if env.Version == "" {
		env.Version = Version
	}
	return agui.CustomEvent{
		BaseEvent: agui.BaseEvent{Type: agui.EventCustom},
		Name:      AGUIEventName,
		Value:     env,
	}
}

// FromCustomEvent extracts an A2UI envelope from an AG-UI custom event. It
// returns ok=false for events that are not A2UI events.
func FromCustomEvent(ev agui.CustomEvent) (env Envelope, ok bool, err error) {
	if ev.Name != AGUIEventName {
		return Envelope{}, false, nil
	}
	raw, err := json.Marshal(ev.Value)
	if err != nil {
		return Envelope{}, false, err
	}
	parsed, err := ParseEnvelope(raw)
	if err != nil {
		return Envelope{}, false, nil
	}
	return parsed, true, nil
}

// AGUIClientEventName is the AG-UI CUSTOM event name carrying client-to-server
// A2UI messages (actions and validation errors).
const AGUIClientEventName = "a2ui_client"

// EnvelopesToCustomEvents converts a batch of envelopes into AG-UI custom
// events, preserving order.
func EnvelopesToCustomEvents(envs []Envelope) []agui.CustomEvent {
	out := make([]agui.CustomEvent, 0, len(envs))
	for _, env := range envs {
		out = append(out, ToCustomEvent(env))
	}
	return out
}

// ClientMessageToCustomEvent wraps an A2UI client-to-server message (action or
// error) as an AG-UI custom event.
func ClientMessageToCustomEvent(cm ClientMessage) (agui.CustomEvent, error) {
	if (cm.Action == nil) == (cm.Error == nil) {
		return agui.CustomEvent{}, errInvalidClientMessage
	}
	return agui.CustomEvent{
		BaseEvent: agui.BaseEvent{Type: agui.EventCustom},
		Name:      AGUIClientEventName,
		Value:     cm,
	}, nil
}

// CustomEventToClientMessage extracts an A2UI ClientMessage from an AG-UI
// custom event. Returns ok=false for non-matching events.
func CustomEventToClientMessage(ev agui.CustomEvent) (ClientMessage, bool, error) {
	if ev.Name != AGUIClientEventName {
		return ClientMessage{}, false, nil
	}
	return decodeClientMessageAny(ev.Value)
}

var errInvalidClientMessage = ClientError{
	Code:    CodeValidationFailed,
	Message: "client message must contain exactly one of action or error",
}
