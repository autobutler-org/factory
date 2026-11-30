package apiclient

import (
	"context"
	"net/http"
	"net/url"
)

// Replayed is how a replayed delivery ended: applied, ignored, rejected,
// and why when it did not simply apply.
type Replayed struct {
	Result string `json:"result"`
	Reason string `json:"reason"`
}

// ReplayDelivery applies the stored delivery id from source again.
func (c *Client) ReplayDelivery(ctx context.Context, source, id string) (Replayed, error) {
	var out Replayed
	_, err := c.Call(ctx, http.MethodPost, "/api/v1/adapters/"+url.PathEscape(source)+"/deliveries/"+url.PathEscape(id)+"/replay", nil, nil, &out)
	return out, err
}
