package nats

import (
	"context"
	"encoding/json"
	"io"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// OAuthBus is the NATS bus of OAuth invalidations; it shares the connection,
// the configuration and the health reporting of the Bus it comes from.
type OAuthBus struct{ bus *Bus }

var _ ports.OAuthInvalidationBus = (*OAuthBus)(nil)

// OAuth returns the bus of OAuth access token invalidations on b's
// connection.
func (b *Bus) OAuth() *OAuthBus { return &OAuthBus{bus: b} }

// oauthWire is the body of an OAuth invalidation: the scope and the one
// identifier it names.
type oauthWire struct {
	Scope    string `json:"scope"`
	GrantID  string `json:"grant_id,omitempty"`
	ClientID string `json:"client_id,omitempty"`
	OrgID    string `json:"org_id,omitempty"`
}

var oauthCodec = codec[model.OAuthInvalidation]{
	subject:  OAuthSubject,
	validate: model.OAuthInvalidation.Validate,
	encode: func(inv model.OAuthInvalidation) any {
		return oauthWire{Scope: string(inv.Scope), GrantID: string(inv.GrantID), ClientID: string(inv.ClientID), OrgID: string(inv.OrgID)}
	},
	decode: func(data []byte) model.OAuthInvalidation {
		var body oauthWire
		if json.Unmarshal(data, &body) != nil {
			return model.OAuthInvalidation{}
		}
		return model.OAuthInvalidation{
			Scope: model.OAuthInvalidationScope(body.Scope), GrantID: model.OAuthGrantID(body.GrantID),
			ClientID: model.OAuthClientID(body.ClientID), OrgID: model.OrgID(body.OrgID),
		}
	},
}

// Publish implements ports.OAuthInvalidationBus. It returns once the server
// has the message; any failure is model.ErrUnavailable.
func (o *OAuthBus) Publish(ctx context.Context, inv model.OAuthInvalidation) error {
	return publish(ctx, o.bus, oauthCodec, inv)
}

// Subscribe implements ports.OAuthInvalidationBus; see Bus.Subscribe.
func (o *OAuthBus) Subscribe(ctx context.Context, handle func(model.OAuthInvalidation), onHealth func(bool)) (io.Closer, error) {
	return subscribe(ctx, o.bus, oauthCodec, handle, onHealth)
}
