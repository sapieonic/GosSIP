package fakeconsumer

import "context"

// WaitEvent waits until an event named event of callID has been accepted and returns it.
func (c *Consumer) WaitEvent(ctx context.Context, callID, event string) (Event, error) {
	return c.WaitEventFunc(ctx, event+" of "+callID, func(e Event) bool {
		return e.CallID == callID && e.Event == event
	})
}

// WaitHangup waits for the hangup event of callID and returns it.
func (c *Consumer) WaitHangup(ctx context.Context, callID string) (Event, error) {
	return c.WaitEvent(ctx, callID, "hangup")
}

// WaitOffer waits for the first accepted inbound offer matching pred (nil matches any).
func (c *Consumer) WaitOffer(ctx context.Context, pred func(Event) bool) (Event, error) {
	return c.WaitEventFunc(ctx, "inbound offer", func(e Event) bool {
		return e.Offer && (pred == nil || pred(e))
	})
}

// WaitEventFunc waits for the first accepted event matching pred; what names it in errors.
func (c *Consumer) WaitEventFunc(ctx context.Context, what string, pred func(Event) bool) (Event, error) {
	var out Event
	err := c.waitFor(ctx, what, func() bool {
		for _, e := range c.events {
			if pred(e) {
				out = e
				return true
			}
		}
		return false
	})
	return out, err
}

// WaitEdgeStart waits for the accepted edge-started event of the edge process bootID ("" for
// any) and returns it.
func (c *Consumer) WaitEdgeStart(ctx context.Context, bootID string) (Event, error) {
	var out Event
	err := c.waitFor(ctx, "edge-started of "+bootID, func() bool {
		for _, e := range c.edgeStarts {
			if bootID == "" || e.BootID() == bootID {
				out = e
				return true
			}
		}
		return false
	})
	return out, err
}

// WaitEdgeStartDeliveries waits until at least n attempts to deliver an edge-started event
// were made (accepted or failed) and returns them.
func (c *Consumer) WaitEdgeStartDeliveries(ctx context.Context, n int) ([]Delivery, error) {
	var out []Delivery
	err := c.waitFor(ctx, "edge-started deliveries", func() bool {
		out = append(out[:0], c.edgeDeliveries...)
		return len(out) >= n
	})
	return out, err
}

// WaitEvents waits until callID has at least n accepted events and returns them.
func (c *Consumer) WaitEvents(ctx context.Context, callID string, n int) ([]Event, error) {
	var out []Event
	err := c.waitFor(ctx, "events of "+callID, func() bool {
		out = c.eventsLocked(callID)
		return len(out) >= n
	})
	return out, err
}

// WaitDeliveries waits until callID has at least n delivery attempts (accepted, failed or
// rejected) and returns them.
func (c *Consumer) WaitDeliveries(ctx context.Context, callID string, n int) ([]Delivery, error) {
	var out []Delivery
	err := c.waitFor(ctx, "deliveries of "+callID, func() bool {
		out = out[:0]
		for _, d := range c.deliveries {
			if callID == "" || d.CallID == callID {
				out = append(out, d)
			}
		}
		return len(out) >= n
	})
	return out, err
}

// WaitRejection waits for the first signature rejection on endpoint ("callback", "offer",
// "stream"; "" for any) and returns it.
func (c *Consumer) WaitRejection(ctx context.Context, endpoint string) (Rejection, error) {
	var out Rejection
	err := c.waitFor(ctx, "rejection", func() bool {
		for _, r := range c.rejections {
			if endpoint == "" || r.Endpoint == endpoint {
				out = r
				return true
			}
		}
		return false
	})
	return out, err
}
