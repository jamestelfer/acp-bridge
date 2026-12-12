package crushevent

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
)

// Parser decodes events with one reusable decoder, which costs less than a
// fresh decoder per event. A Parser is not safe for concurrent use; the bridge
// keeps one per event stream.
type Parser struct {
	dec jsontext.Decoder
	buf bytes.Buffer // what dec reads: a view of the data being parsed, not a copy
	// opts is nil on the fast path. After a part of the wrong shape, which the
	// decoder cannot read past, the event is read again with every part read
	// apart, so that the part is the only thing lost.
	opts []json.Options
}

// errPartShape marks a message part whose data did not fit its type, on the
// fast path.
var errPartShape = errors.New("message part data has the wrong shape")

// Parse decodes the data field of one SSE event. It reads the event in one
// pass when each object names its type before its payload, as Crush encodes
// them, and in two passes when it does not.
//
// The Event holds Data, and Permission.Raw points into it, so the caller must
// not change data afterwards. A message part whose data does not fit its type
// is reported in Part.Err, not as an error of the event.
func (p *Parser) Parse(data []byte) (Event, error) {
	ev := Event{Data: data}
	err := p.parseEvent(&ev, data)
	if errors.Is(err, errPartShape) {
		ev = Event{Data: data}
		p.opts = []json.Options{json.WithUnmarshalers(json.UnmarshalFromFunc(p.partApart))}
		err = p.parseEvent(&ev, data)
		p.opts = nil
	}
	if err != nil {
		return Event{Data: data}, fmt.Errorf("decode event: %w", err)
	}
	return ev, nil
}

func (p *Parser) parseEvent(ev *Event, data []byte) error {
	p.reset(data)
	var early jsontext.Value // a payload that came before the type that says how to read it
	err := p.object(func(name jsontext.Value) error {
		switch string(name) {
		case `"type"`:
			return json.UnmarshalDecode(&p.dec, &ev.Type)
		case `"payload"`:
			if ev.Type == "" {
				v, err := p.dec.ReadValue()
				early = v.Clone()
				return err
			}
			return p.inner(ev, data)
		}
		return p.dec.SkipValue()
	})
	if err == nil {
		err = p.atEnd()
	}
	if err != nil || early == nil {
		return err
	}
	return p.parseEnvelope(ev, early)
}

// parseEnvelope decodes an inner envelope held apart from the event's data.
func (p *Parser) parseEnvelope(ev *Event, envelope jsontext.Value) error {
	p.reset(envelope)
	return p.inner(ev, envelope)
}

// reset points the decoder at data. A decoder reading a *bytes.Buffer parses
// from it without copying.
func (p *Parser) reset(data []byte) {
	p.buf = *bytes.NewBuffer(data)
	p.dec.Reset(&p.buf)
}

// atEnd reports an error when anything but white space follows the value the
// decoder has just read.
func (p *Parser) atEnd() error {
	_, err := p.dec.ReadToken()
	switch {
	case errors.Is(err, io.EOF):
		return nil
	case err == nil:
		return errors.New("unexpected data after the value")
	}
	return err
}

// inner reads the inner envelope, {"type": change, "payload": …}, at the
// decoder's position. The change need not come first: the body is read the
// same way whatever it is. src is the bytes the decoder reads from.
func (p *Parser) inner(ev *Event, src []byte) error {
	return p.object(func(name jsontext.Value) error {
		switch string(name) {
		case `"type"`:
			return json.UnmarshalDecode(&p.dec, &ev.Change)
		case `"payload"`:
			return p.body(ev, src)
		}
		return p.dec.SkipValue()
	})
}

// object reads a JSON object at the decoder's position, calling field with
// each member's name, quoted as in the input, when the decoder is at the start
// of its value. field must consume the value. A name is compared as bytes so
// that no string is made for it.
func (p *Parser) object(field func(name jsontext.Value) error) error {
	t, err := p.dec.ReadToken()
	if err != nil {
		return err
	}
	if t.Kind() != '{' {
		return fmt.Errorf("expected an object, found %v", t.Kind())
	}
	for p.dec.PeekKind() != '}' {
		name, err := p.dec.ReadValue() // the quoted name, valid until the next read
		if err != nil {
			return err
		}
		if err := field(name); err != nil {
			return err
		}
	}
	_, err = p.dec.ReadToken()
	return err
}

// body decodes the inner payload at the decoder's position by the event's type.
func (p *Parser) body(ev *Event, src []byte) error {
	switch ev.Type {
	case "message":
		ev.Message = new(Message)
		return json.UnmarshalDecode(&p.dec, ev.Message, p.opts...)
	case "permission_request":
		ev.Permission = new(Permission)
		start := p.dec.InputOffset()
		if err := json.UnmarshalDecode(&p.dec, ev.Permission); err != nil {
			return err
		}
		ev.Permission.Raw = trimValue(src[start:p.dec.InputOffset()])
		return nil
	case "question_batch_request":
		ev.Questions = new(QuestionBatch)
		return json.UnmarshalDecode(&p.dec, ev.Questions)
	case "question_batch_notification":
		ev.Resolved = new(QuestionResolved)
		return json.UnmarshalDecode(&p.dec, ev.Resolved)
	case "permission_notification":
		ev.Notified = new(PermissionNotice)
		return json.UnmarshalDecode(&p.dec, ev.Notified)
	case "session":
		ev.Session = new(Session)
		return json.UnmarshalDecode(&p.dec, ev.Session)
	case "run_complete":
		ev.RunComplete = new(RunComplete)
		return json.UnmarshalDecode(&p.dec, ev.RunComplete)
	case "tool_progress":
		ev.Progress = new(ToolProgress)
		return json.UnmarshalDecode(&p.dec, ev.Progress)
	}
	return p.sessionID(ev)
}

// sessionID reads the session an event of a type the bridge does not know
// names. Such an event may name none, and a payload of another shape is no
// error.
func (p *Parser) sessionID(ev *Event) error {
	if p.dec.PeekKind() != '{' {
		return p.dec.SkipValue()
	}
	return p.object(func(name jsontext.Value) error {
		if string(name) != `"session_id"` || p.dec.PeekKind() != '"' {
			return p.dec.SkipValue()
		}
		return json.UnmarshalDecode(&p.dec, &ev.SessionID)
	})
}

// trimValue drops the colon and white space that precede a value read from an
// object member.
func trimValue(b []byte) jsontext.Value {
	return bytes.TrimLeft(b, ": \t\r\n")
}

// ParseMessage decodes one stored message, as Crush's message list returns it.
func ParseMessage(raw []byte) (*Message, error) {
	var p Parser
	return p.ParseMessage(raw)
}

// ParseMessage decodes one stored message with the parser's decoder.
func (p *Parser) ParseMessage(raw []byte) (*Message, error) {
	m, err := p.decodeMessage(raw)
	if errors.Is(err, errPartShape) {
		p.opts = []json.Options{json.WithUnmarshalers(json.UnmarshalFromFunc(p.partApart))}
		m, err = p.decodeMessage(raw)
		p.opts = nil
	}
	if err != nil {
		return nil, fmt.Errorf("decode message: %w", err)
	}
	return m, nil
}

func (p *Parser) decodeMessage(raw []byte) (*Message, error) {
	p.reset(raw)
	m := new(Message)
	if err := json.UnmarshalDecode(&p.dec, m, p.opts...); err != nil {
		return nil, err
	}
	if err := p.atEnd(); err != nil {
		return nil, err
	}
	return m, nil
}

// partApart reads a message part whole, then its data apart from the rest, so
// that data of the wrong shape is the part's error and the decoder is left
// after the part.
func (p *Parser) partApart(dec *jsontext.Decoder, part *Part) error {
	v, err := dec.ReadValue()
	if err != nil {
		return err
	}
	if v.Kind() != '{' {
		*part = Part{Err: errors.New("message part is not an object")}
		return nil
	}
	var raw struct {
		Type string         `json:"type"`
		Data jsontext.Value `json:"data"`
	}
	if err := json.Unmarshal(v, &raw); err != nil {
		*part = Part{Err: err} // a member of the part has the wrong type: the part's error, not the stream's
		return nil             //nolint:nilerr
	}
	*part = Part{Type: raw.Type}
	if raw.Data == nil {
		return nil
	}
	if err := part.data(jsontext.NewDecoder(bytes.NewReader(raw.Data))); err != nil {
		*part = Part{Type: raw.Type, Err: err, callID: callIDOf(raw.Type, raw.Data)}
	}
	return nil
}

// UnmarshalJSONFrom decodes a message part: its type, then its data into the
// shape the type names. A part whose data comes before its type is decoded
// from a copy, in a second pass.
func (p *Part) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	*p = Part{}
	var early jsontext.Value
	if dec.PeekKind() != '{' {
		if err := dec.SkipValue(); err != nil {
			return err
		}
		return fmt.Errorf("%w: a part is not an object", errPartShape)
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	for dec.PeekKind() != '}' {
		name, err := dec.ReadValue()
		if err != nil {
			return err
		}
		switch string(name) {
		case `"type"`:
			if err := json.UnmarshalDecode(dec, &p.Type); err != nil {
				return shapeError(err)
			}
		case `"data"`:
			if p.Type == "" {
				v, err := dec.ReadValue()
				early = v.Clone()
				if err != nil {
					return err
				}
				continue
			}
			if err := p.data(dec); err != nil {
				return shapeError(err)
			}
		default:
			if err := dec.SkipValue(); err != nil {
				return err
			}
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	if early != nil {
		return p.dataFrom(early)
	}
	return nil
}

// shapeError marks err, a failure to decode a part's data, as one the decoder
// cannot read past when it is a mismatch of shape.
func shapeError(err error) error {
	if _, ok := errors.AsType[*json.SemanticError](err); ok {
		return fmt.Errorf("%w: %w", errPartShape, err)
	}
	return err
}

// data decodes the part's data at the decoder's position by the part's type.
func (p *Part) data(dec *jsontext.Decoder) error {
	var err error
	switch p.Type {
	case "text":
		p.Text = new(Text)
		err = json.UnmarshalDecode(dec, p.Text)
	case "reasoning":
		p.Reasoning = new(Reasoning)
		err = json.UnmarshalDecode(dec, p.Reasoning)
	case "tool_call":
		p.ToolCall = new(ToolCall)
		err = json.UnmarshalDecode(dec, p.ToolCall)
	case "tool_result":
		p.ToolResult = new(ToolResult)
		err = json.UnmarshalDecode(dec, p.ToolResult)
	case "finish":
		p.Finish = new(Finish)
		err = json.UnmarshalDecode(dec, p.Finish)
	case "sub_agent_report":
		p.Report = new(Report)
		err = json.UnmarshalDecode(dec, p.Report)
	default:
		return dec.SkipValue()
	}
	return err
}

// callIDOf reads the tool call a part of the given type names, ignoring every
// other member, which may be what is of the wrong shape.
func callIDOf(partType string, data jsontext.Value) string {
	var d struct {
		ID         string `json:"id"`
		ToolCallID string `json:"tool_call_id"`
	}
	_ = json.Unmarshal(data, &d) // whatever it read before a mismatch is what it keeps
	switch partType {
	case "tool_call":
		return d.ID
	case "tool_result":
		return d.ToolCallID
	}
	return ""
}

func (p *Part) dataFrom(v jsontext.Value) error {
	return shapeError(p.data(jsontext.NewDecoder(bytes.NewReader(v))))
}
