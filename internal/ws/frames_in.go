package ws

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// InFrame is a frame received from the consumer: InMedia, InMark or InClear.
type InFrame interface{ inFrame() }

// InMedia is audio to play to the trunk (ws-media.json#/$defs/from_consumer): 1 to 16000
// bytes of A-law, already base64-decoded. The receiver re-cuts it into 20 ms frames.
type InMedia struct {
	Payload []byte
}

// InMark is a play-out checkpoint (ws-mark.json#/$defs/from_consumer).
type InMark struct {
	Name string
}

// InClear flushes queued play-out audio (ws-clear.json).
type InClear struct{}

func (InMedia) inFrame() {}
func (InMark) inFrame()  {}
func (InClear) inFrame() {}

// maxPayloadChars is the schema's maxLength for a consumer media payload.
const maxPayloadChars = 21336

// DecodeConsumerFrame decodes one consumer → edge text frame strictly, as the schemas
// require: exactly one JSON object, exact (case-sensitive) property names, no unknown or
// duplicate properties, the right JSON types, and the value constraints of the schema. It
// returns *InvalidFrameError for anything else.
func DecodeConsumerFrame(data []byte) (InFrame, error) {
	fields, err := strictObject(data)
	if err != nil {
		return nil, err
	}
	rawEvent, ok := fields["event"]
	if !ok {
		return nil, invalid(InvalidEvent, "missing event")
	}
	event, err := jsonString(rawEvent)
	if err != nil {
		return nil, invalid(InvalidEvent, "event is not a string")
	}
	switch event {
	case "media":
		if err := onlyFields(fields, "event", "payload"); err != nil {
			return nil, err
		}
		payload, err := requiredString(fields, "payload")
		if err != nil {
			return nil, err
		}
		audio, err := decodePayload(payload)
		if err != nil {
			return nil, err
		}
		return InMedia{Payload: audio}, nil
	case "mark":
		if err := onlyFields(fields, "event", "name"); err != nil {
			return nil, err
		}
		name, err := requiredString(fields, "name")
		if err != nil {
			return nil, err
		}
		if !validMarkName(name) {
			return nil, invalid(InvalidValue, "name must be 1 to 256 characters")
		}
		return InMark{Name: name}, nil
	case "clear":
		if err := onlyFields(fields, "event"); err != nil {
			return nil, err
		}
		return InClear{}, nil
	default:
		return nil, invalid(InvalidEvent, fmt.Sprintf("event %q is not sent by consumers", event))
	}
}

// strictObject parses data as exactly one JSON object and returns its members, rejecting
// duplicate names and trailing data.
func strictObject(data []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return nil, invalid(InvalidJSON, err.Error())
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, invalid(InvalidJSON, "not a JSON object")
	}
	fields := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, invalid(InvalidJSON, err.Error())
		}
		key, ok := tok.(string)
		if !ok {
			return nil, invalid(InvalidJSON, "object key is not a string")
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, invalid(InvalidJSON, err.Error())
		}
		if _, dup := fields[key]; dup {
			return nil, invalid(InvalidField, fmt.Sprintf("duplicate property %q", key))
		}
		fields[key] = raw
	}
	if _, err := dec.Token(); err != nil { // the closing '}'
		return nil, invalid(InvalidJSON, err.Error())
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, invalid(InvalidJSON, "trailing data after the object")
	}
	return fields, nil
}

func onlyFields(fields map[string]json.RawMessage, allowed ...string) error {
	for k := range fields {
		ok := false
		for _, a := range allowed {
			if k == a {
				ok = true
				break
			}
		}
		if !ok {
			return invalid(InvalidField, fmt.Sprintf("unknown property %q", k))
		}
	}
	return nil
}

func requiredString(fields map[string]json.RawMessage, name string) (string, error) {
	raw, ok := fields[name]
	if !ok {
		return "", invalid(InvalidMissing, name)
	}
	s, err := jsonString(raw)
	if err != nil {
		return "", invalid(InvalidValue, name+" is not a string")
	}
	return s, nil
}

// jsonString decodes raw only if it is a JSON string (not null, number, ...).
func jsonString(raw json.RawMessage) (string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", errors.New("not a string")
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", err
	}
	return s, nil
}

// decodePayload checks the schema's pattern and length for a consumer payload (standard
// alphabet, padded, no whitespace) and decodes it.
func decodePayload(p string) ([]byte, error) {
	if len(p) < 4 || len(p)%4 != 0 {
		return nil, invalid(InvalidValue, "payload is not padded base64 of at least one byte")
	}
	if len(p) > maxPayloadChars {
		return nil, invalid(InvalidTooLarge, fmt.Sprintf("payload longer than %d characters", maxPayloadChars))
	}
	pad := 0
	switch {
	case p[len(p)-2] == '=' && p[len(p)-1] == '=':
		pad = 2
	case p[len(p)-1] == '=':
		pad = 1
	}
	for i := 0; i < len(p)-pad; i++ {
		if !isB64(p[i]) {
			return nil, invalid(InvalidValue, "payload is not standard base64")
		}
	}
	audio, err := base64.StdEncoding.DecodeString(p)
	if err != nil {
		return nil, invalid(InvalidValue, "payload is not standard base64")
	}
	if len(audio) > MaxConsumerPayload {
		return nil, invalid(InvalidTooLarge, fmt.Sprintf("payload is %d bytes, over %d", len(audio), MaxConsumerPayload))
	}
	return audio, nil
}

func isB64(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/'
}

// EncodeConsumerFrame encodes a consumer → edge frame. It is meant for the fake consumer and
// tests; it does not check the frame.
func EncodeConsumerFrame(f InFrame) ([]byte, error) {
	switch v := f.(type) {
	case InMedia:
		return json.Marshal(struct {
			Event   string `json:"event"`
			Payload string `json:"payload"`
		}{"media", base64.StdEncoding.EncodeToString(v.Payload)})
	case InMark:
		return json.Marshal(struct {
			Event string `json:"event"`
			Name  string `json:"name"`
		}{"mark", v.Name})
	case InClear:
		return []byte(`{"event":"clear"}`), nil
	}
	return nil, fmt.Errorf("ws: unknown consumer frame type %T", f)
}
