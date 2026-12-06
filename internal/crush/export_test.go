package crush

import "time"

// IsLocal exposes isLocal to the external tests.
var IsLocal = isLocal

// SetWaits changes the deadlines the client puts on its calls.
func (c *Client) SetWaits(call, open, streamHeader time.Duration) {
	c.waits = waits{call, open, streamHeader}
}
