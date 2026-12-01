package bridge

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
)

// The ACP taps change a JSON-RPC line only by adding or removing the
// traceparent in params._meta. The helpers here locate members by byte offset,
// so everything else in the line, including its whitespace and key order, is
// left as the sender wrote it.

// member is one member of a JSON object: its key, and where it lies in the line.
type member struct {
	key      string
	start    int // the key's opening quote
	valStart int
	valEnd   int
}

// object is a JSON object located in a line.
type object struct {
	open    int // the offset just after its opening brace
	closing int // the offset of its closing brace
	members []member
}

// objectAt parses the object that fills line[from:to] apart from surrounding
// whitespace. It reports false when that range is not an object.
func objectAt(line []byte, from, to int) (object, bool) {
	rangeBytes := line[from:to]
	lead := len(rangeBytes) - len(bytes.TrimLeft(rangeBytes, " \t\r\n"))
	body := bytes.TrimRight(rangeBytes[lead:], " \t\r\n")
	base := from + lead

	dec := jsontext.NewDecoder(bytes.NewReader(body), decodeOptions)
	if tok, err := dec.ReadToken(); err != nil || tok.Kind() != '{' {
		return object{}, false
	}
	obj := object{open: base + int(dec.InputOffset()), closing: base + len(body) - 1}
	for dec.PeekKind() != '}' {
		// A value read from the decoder is valid only until the next read.
		key, err := dec.ReadValue()
		if err != nil {
			return object{}, false
		}
		keyEnd, keyLen := int(dec.InputOffset()), len(key)
		var name string
		if json.Unmarshal(key, &name, decodeOptions) != nil {
			return object{}, false
		}
		val, err := dec.ReadValue()
		if err != nil {
			return object{}, false
		}
		valEnd, valLen := int(dec.InputOffset()), len(val)
		obj.members = append(obj.members, member{
			key: name, start: base + keyEnd - keyLen, valStart: base + valEnd - valLen, valEnd: base + valEnd,
		})
	}
	return obj, true
}

// find returns the last member named key, as the SDK's decoder does when a name
// repeats.
func (o object) find(key string) (member, int, bool) {
	for i, m := range slices.Backward(o.members) {
		if m.key == key {
			return m, i, true
		}
	}
	return member{}, 0, false
}

// decodeOptions make the taps read what the SDK reads: a repeated name and an
// invalid UTF-8 byte are accepted rather than rejected.
var decodeOptions = json.JoinOptions(jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))

func splice(b []byte, from, to int, insert string) []byte {
	out := make([]byte, 0, len(b)-(to-from)+len(insert))
	out = append(out, b[:from]...)
	out = append(out, insert...)
	return append(out, b[to:]...)
}

// insertMember is the text that adds member to an object that has others.
func insertMember(text string, hasMembers bool) string {
	if hasMembers {
		return text + ","
	}
	return text
}

// stampTraceparent puts traceparent in the line's params._meta, adding what is
// missing. It reports false, with the line unchanged, when the line has no
// params object to stamp.
func stampTraceparent(line []byte, traceparent string) ([]byte, bool) {
	quoted := `"` + traceparent + `"`
	meta := `"_meta":{"traceparent":` + quoted + `}`

	top, ok := objectAt(line, 0, len(line))
	if !ok {
		return line, false
	}
	pm, _, ok := top.find("params")
	if !ok {
		return splice(line, top.closing, top.closing, insertLeading(`"params":{`+meta+`}`, len(top.members) > 0)), true
	}
	params, ok := objectAt(line, pm.valStart, pm.valEnd)
	if !ok {
		return line, false
	}
	mm, _, ok := params.find("_meta")
	if !ok {
		return splice(line, params.open, params.open, insertMember(meta, len(params.members) > 0)), true
	}
	if bytes.Equal(bytes.TrimSpace(line[mm.valStart:mm.valEnd]), []byte("null")) {
		return splice(line, mm.valStart, mm.valEnd, `{"traceparent":`+quoted+`}`), true
	}
	metaObj, ok := objectAt(line, mm.valStart, mm.valEnd)
	if !ok {
		return line, false
	}
	if tp, _, ok := metaObj.find("traceparent"); ok {
		return splice(line, tp.valStart, tp.valEnd, quoted), true
	}
	return splice(line, metaObj.open, metaObj.open, insertMember(`"traceparent":`+quoted, len(metaObj.members) > 0)), true
}

// insertLeading is the text that adds a member at the end of an object that
// may already have others.
func insertLeading(text string, hasMembers bool) string {
	if hasMembers {
		return "," + text
	}
	return text
}

// stripTraceparent removes params._meta.traceparent from the line, and _meta
// when that leaves it empty. It returns the line and the traceparent it held;
// a line with none is returned unchanged with an empty traceparent.
func stripTraceparent(line []byte) ([]byte, string) {
	top, ok := objectAt(line, 0, len(line))
	if !ok {
		return line, ""
	}
	pm, _, ok := top.find("params")
	if !ok {
		return line, ""
	}
	params, ok := objectAt(line, pm.valStart, pm.valEnd)
	if !ok {
		return line, ""
	}
	mm, mi, ok := params.find("_meta")
	if !ok {
		return line, ""
	}
	metaObj, ok := objectAt(line, mm.valStart, mm.valEnd)
	if !ok {
		return line, ""
	}
	tp, ti, ok := metaObj.find("traceparent")
	if !ok {
		return line, ""
	}
	var value string
	if json.Unmarshal(line[tp.valStart:tp.valEnd], &value, decodeOptions) != nil {
		return line, ""
	}
	if len(metaObj.members) == 1 {
		from, to := removal(params.members, mi)
		return splice(line, from, to, ""), value
	}
	from, to := removal(metaObj.members, ti)
	return splice(line, from, to, ""), value
}

// removal is the range to cut to remove member i, with the comma that
// separates it from a neighbour.
func removal(ms []member, i int) (from, to int) {
	switch {
	case len(ms) == 1:
		return ms[i].start, ms[i].valEnd
	case i < len(ms)-1:
		return ms[i].start, ms[i+1].start
	default:
		return ms[i-1].valEnd, ms[i].valEnd
	}
}
