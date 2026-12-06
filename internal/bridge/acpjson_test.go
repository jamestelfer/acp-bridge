package bridge

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

const tp = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

func TestStampTraceparent(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		in, want string
		ok       bool
	}{
		"params without _meta": {
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"_meta":{"traceparent":"` + tp + `"},"protocolVersion":1}}`, true,
		},
		"empty params": {
			`{"jsonrpc":"2.0","method":"x","params":{}}`,
			`{"jsonrpc":"2.0","method":"x","params":{"_meta":{"traceparent":"` + tp + `"}}}`, true,
		},
		"_meta without traceparent": {
			`{"method":"x","params":{"_meta":{"baggage":"a=b"},"k":1}}`,
			`{"method":"x","params":{"_meta":{"traceparent":"` + tp + `","baggage":"a=b"},"k":1}}`, true,
		},
		"empty _meta": {
			`{"method":"x","params":{"_meta":{},"k":1}}`,
			`{"method":"x","params":{"_meta":{"traceparent":"` + tp + `"},"k":1}}`, true,
		},
		"null _meta": {
			`{"method":"x","params":{"_meta":null,"k":1}}`,
			`{"method":"x","params":{"_meta":{"traceparent":"` + tp + `"},"k":1}}`, true,
		},
		"editor traceparent replaced": {
			`{"method":"x","params":{"_meta":{"traceparent":"00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-01","baggage":"a=b"}}}`,
			`{"method":"x","params":{"_meta":{"traceparent":"` + tp + `","baggage":"a=b"}}}`, true,
		},
		"whitespace elsewhere is kept": {
			"{ \"method\" : \"x\" , \"params\" : { \"k\" : [1, 2] } }",
			"{ \"method\" : \"x\" , \"params\" : {\"_meta\":{\"traceparent\":\"" + tp + "\"}, \"k\" : [1, 2] } }", true,
		},
		"no params": {
			`{"jsonrpc":"2.0","method":"x"}`,
			`{"jsonrpc":"2.0","method":"x","params":{"_meta":{"traceparent":"` + tp + `"}}}`, true,
		},
		"params not an object": {`{"method":"x","params":[1]}`, `{"method":"x","params":[1]}`, false},
		"_meta not an object":  {`{"method":"x","params":{"_meta":3}}`, `{"method":"x","params":{"_meta":3}}`, false},
		"not an object":        {`[1]`, `[1]`, false},
		"strings with braces": {
			`{"method":"x","params":{"text":"} {","_meta":{}}}`,
			`{"method":"x","params":{"text":"} {","_meta":{"traceparent":"` + tp + `"}}}`, true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, ok := stampTraceparent([]byte(tc.in), tp)

			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, string(got))
		})
	}
}

func TestStripTraceparent(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		in, want, wantTP string
	}{
		"only member of _meta removes _meta": {
			`{"method":"x","params":{"_meta":{"traceparent":"` + tp + `"},"k":1}}`,
			`{"method":"x","params":{"k":1}}`, tp,
		},
		"only member of _meta and of params": {
			`{"method":"x","params":{"_meta":{"traceparent":"` + tp + `"}}}`,
			`{"method":"x","params":{}}`, tp,
		},
		"_meta is last in params": {
			`{"method":"x","params":{"k":1,"_meta":{"traceparent":"` + tp + `"}}}`,
			`{"method":"x","params":{"k":1}}`, tp,
		},
		"other _meta members stay (first)": {
			`{"method":"x","params":{"_meta":{"traceparent":"` + tp + `","baggage":"a=b"}}}`,
			`{"method":"x","params":{"_meta":{"baggage":"a=b"}}}`, tp,
		},
		"other _meta members stay (last)": {
			`{"method":"x","params":{"_meta":{"baggage":"a=b","traceparent":"` + tp + `"}}}`,
			`{"method":"x","params":{"_meta":{"baggage":"a=b"}}}`, tp,
		},
		"other _meta members stay (middle)": {
			`{"method":"x","params":{"_meta":{"a":1,"traceparent":"` + tp + `","b":2}}}`,
			`{"method":"x","params":{"_meta":{"a":1,"b":2}}}`, tp,
		},
		"no stamp":  {`{"method":"x","params":{"k":1}}`, `{"method":"x","params":{"k":1}}`, ""},
		"no params": {`{"id":1,"result":{}}`, `{"id":1,"result":{}}`, ""},
		"not json":  {`oops`, `oops`, ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, gotTP := stripTraceparent([]byte(tc.in))

			assert.Equal(t, tc.want, string(got))
			assert.Equal(t, tc.wantTP, gotTP)
		})
	}
}

func TestTapsReadWhatTheSDKReads(t *testing.T) {
	t.Parallel()
	t.Run("a repeated name: the last one wins, as in the SDK", func(t *testing.T) {
		t.Parallel()
		line := `{"method":"x","params":{"a":1},"params":{"b":2}}`

		got, ok := stampTraceparent([]byte(line), tp)

		assert.True(t, ok)
		stamped := `{"method":"x","params":{"a":1},"params":{"_meta":{"traceparent":"` + tp + `"},"b":2}}`
		assert.Equal(t, stamped, string(got))
		stripped, gotTP := stripTraceparent(got)
		assert.Equal(t, tp, gotTP)
		assert.Equal(t, line, string(stripped))
	})
	t.Run("an invalid UTF-8 byte in a string", func(t *testing.T) {
		t.Parallel()
		line := "{\"method\":\"x\",\"params\":{\"text\":\"bad \xff byte\"}}"

		got, ok := stampTraceparent([]byte(line), tp)

		assert.True(t, ok)
		stripped, gotTP := stripTraceparent(got)
		assert.Equal(t, tp, gotTP)
		assert.Equal(t, line, string(stripped), "the bytes are left alone")
	})
}

func TestStampThenStripRestoresEveryLineWithoutAStamp(t *testing.T) {
	t.Parallel()
	lines := []string{
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/p","mcpServers":[]}}`,
		`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"s"}}`,
		`{"jsonrpc":"2.0","id":"abc","method":"session/prompt","params":{"sessionId":"s","prompt":[{"type":"text","text":"} \" {"}]}}`,
		`{"jsonrpc":"2.0","id":3,"method":"x","params":{"_meta":{"baggage":"a=b"}}}`,
	}
	for _, line := range lines {
		stamped, ok := stampTraceparent([]byte(line), tp)
		assert.True(t, ok)
		stripped, gotTP := stripTraceparent(stamped)
		assert.Equal(t, tp, gotTP)
		assert.Equal(t, line, string(stripped))
	}
}
