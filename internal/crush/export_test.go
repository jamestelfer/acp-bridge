package crush

import "time"

// IsLocal exposes isLocal to the external tests.
var IsLocal = isLocal

// SetWaits changes the deadlines the client puts on its calls.
func (c *Client) SetWaits(call, open, streamHeader time.Duration) {
	c.waits.call, c.waits.open, c.waits.streamHeader = call, open, streamHeader
}

// SetSummarizeWait changes the deadline on compacting a session.
func (c *Client) SetSummarizeWait(d time.Duration) { c.waits.summarize = d }

// SetStreamIdle changes how long an event stream may be silent before the
// client asks the server whether it is alive.
func (c *Client) SetStreamIdle(d time.Duration) { c.waits.streamIdle = d }

// CheckVersion exposes checkVersion to the external tests.
var CheckVersion = checkVersion
