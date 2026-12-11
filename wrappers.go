package portos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"strings"
	"time"

	"github.com/portpowered/portos-go/generated/api"
	"github.com/portpowered/portos-go/generated/capabilities"
	"github.com/portpowered/portos-go/generated/models"
)

// Opt is a field that can be absent, JSON null or a value (see models.Opt).
type Opt[T any] = models.Opt[T]

// Some returns an Opt holding v.
func Some[T any](v T) Opt[T] { return models.Some(v) }

// Null returns an Opt that encodes as JSON null.
func Null[T any]() Opt[T] { return models.Null[T]() }

// Ptr returns a pointer to v, for optional fields and parameters.
func Ptr[T any](v T) *T { return &v }

// Target is the recipient of a capability message: one endpoint, one group, or the endpoints a
// query selects.
type Target struct {
	Type models.CreateMessageTargetType
	// ID is the full ID, e.g. "port1/principals/<id>/endpoints/<id>". Empty for a query target.
	ID string
	// Query selects the recipients instead of ID.
	Query *models.Query
	// RouteID optionally selects one provider route of the target.
	RouteID string
}

// EndpointTarget addresses an endpoint by its full ID.
func EndpointTarget(id string) Target {
	return Target{Type: models.CreateMessageTargetTypeEndpoint, ID: id}
}

// GroupTarget addresses an endpoint group by its full ID.
func GroupTarget(id string) Target {
	return Target{Type: models.CreateMessageTargetTypeGroup, ID: id}
}

// QueryTarget addresses every endpoint q selects (the server caps recipients at 100).
func QueryTarget(q models.Query) Target {
	return Target{Query: &q}
}

// ControlOption adjusts the message request Control builds.
type ControlOption func(*models.CreateMessageRequest)

// WithResponseType sets how long creation waits: SYNC until every delivery is final,
// FIRE_FORGET only for storage, AUTO per plugin declaration.
func WithResponseType(t models.CreateMessageRequestResponseType) ControlOption {
	return func(r *models.CreateMessageRequest) { r.ResponseType = &t }
}

// Control sends a capability message to target as a durable message request
// (upsertMessageRequest, POST /message-requests) and returns that request:
//
//	mr, err := client.Control(ctx, portos.EndpointTarget(id), power.TurnOff())
//	mr, err = client.WaitForResult(ctx, mr.ID)
//
// The client sends a fresh Idempotency-Key (reused across retries) unless ctx carries one from
// WithIdempotencyKey. A retry with the same key attaches to the same request and never resends.
func (c *Client) Control(ctx context.Context, target Target, msg capabilities.Message, opts ...ControlOption) (*models.MessageRequest, error) {
	if target.ID == "" && target.Query == nil {
		return nil, errors.New("portos: Control: target has no ID or query")
	}
	if msg.Namespace == "" || msg.Name == "" {
		return nil, errors.New("portos: Control: message has no namespace or name")
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("portos: Control: encode %s: %w", msg, err)
	}
	req := models.CreateMessageRequest{Message: models.CapabilityRequestMessageFromRaw(raw), Target: models.CreateMessageTarget{Query: target.Query}}
	if target.Type != "" {
		req.Target.Type = &target.Type
	}
	if target.ID != "" {
		req.Target.ID = &target.ID
	}
	if target.RouteID != "" {
		req.Target.RouteID = &target.RouteID
	}
	for _, o := range opts {
		o(&req)
	}
	return c.Messages.UpsertRequest(ctx, nil, &req)
}

// IsFinal reports whether a message request status can no longer change: anything but QUEUED
// and IN_PROGRESS, so statuses added after this SDK was generated count as final.
func IsFinal(s models.MessageRequestStatus) bool {
	return s != models.MessageRequestStatusQueued && s != models.MessageRequestStatusInProgress
}

// WaitForResult waits until message request id is final and returns it. It long-polls
// getMessageRequest: each call sends the last representation's ETag in If-None-Match with
// "Prefer: wait=<n>", so the server answers when the request changes, or 304 when the wait
// elapses. Cancel ctx to stop waiting; the request's own deadline bounds it server-side.
func (c *Client) WaitForResult(ctx context.Context, id string) (*models.MessageRequest, error) {
	var h http.Header
	cur, err := c.Messages.GetRequest(WithResponseHeader(ctx, &h), &api.GetMessageRequestParams{ID: id})
	if err != nil {
		return nil, err
	}
	etag := h.Get("ETag")
	prefer := fmt.Sprintf("wait=%d", c.longPollSeconds())
	for !IsFinal(cur.Status) {
		start := c.clock.Now()
		p := &api.GetMessageRequestParams{ID: id, Prefer: &prefer}
		if etag != "" {
			t := models.EntityTagCondition(etag)
			p.IfNoneMatch = &t
		}
		next, err := c.Messages.GetRequest(WithResponseHeader(ctx, &h), p)
		switch {
		case err == nil:
			cur = next
			etag = h.Get("ETag")
			continue
		case !IsStatus(err, http.StatusNotModified):
			return nil, err
		}
		// 304: unchanged after the wait. If the server answered early (no wait support or no
		// ETag), pause so this loop never spins.
		if c.clock.Now().Sub(start) < time.Second {
			if err := c.clock.Sleep(ctx, time.Second); err != nil {
				return nil, err
			}
		}
	}
	return cur, nil
}

// longPollSeconds is the Prefer wait: the server cap (30 s), kept 5 s under the per-attempt
// timeout so a held request is not cut off by it.
func (c *Client) longPollSeconds() int {
	n := 30
	if c.timeout > 0 {
		n = min(n, int(c.timeout/time.Second)-5)
	}
	return max(n, 1)
}

// ListEndpoints iterates over every endpoint listEndpoints returns for params (nil: the
// caller's enabled endpoints), fetching pages as needed.
func (c *Client) ListEndpoints(ctx context.Context, params *api.ListEndpointsParams) iter.Seq2[models.Endpoint, error] {
	return c.Endpoints.ListAll(ctx, params)
}

// Match is a query leaf: key equals value. Keys for endpoints: id, name, type, ownerId,
// manufacturer, model, serialNumber, enablement, interfaces, groupId.
func Match(key, value string) models.Query {
	return models.Query{Match: &models.QueryComparator{Key: &key, Value: &value}}
}

// And matches when every query matches.
func And(qs ...models.Query) models.Query { return models.Query{And: qs} }

// Or matches when any query matches.
func Or(qs ...models.Query) models.Query { return models.Query{Or: qs} }

// Not negates q.
func Not(q models.Query) models.Query { return models.Query{Not: &q} }

// QueryOption adjusts an endpointQuery request.
type QueryOption func(*models.EndpointQueryRequest)

// WithAttributes expands each endpoint's reported attribute state.
func WithAttributes() QueryOption {
	return func(r *models.EndpointQueryRequest) {
		r.Expand = []models.EndpointQueryRequestExpandItem{models.EndpointQueryRequestExpandItemInterfacesAttributes}
	}
}

// WithPageSize sets the page size (1-100).
func WithPageSize(n int) QueryOption {
	return func(r *models.EndpointQueryRequest) {
		if r.PaginationContext == nil {
			r.PaginationContext = &models.PaginationRequestContext{}
		}
		v := int64(n)
		r.PaginationContext.MaxResults = &v
	}
}

// QueryEndpoints iterates over the endpoints matching q (endpointQuery, POST /endpoint-query),
// following nextToken across pages:
//
//	for ep, err := range client.QueryEndpoints(ctx, portos.Match("name", "Floor lamp")) { ... }
func (c *Client) QueryEndpoints(ctx context.Context, q models.Query, opts ...QueryOption) iter.Seq2[models.Endpoint, error] {
	return func(yield func(models.Endpoint, error) bool) {
		req := models.EndpointQueryRequest{Query: q}
		for _, o := range opts {
			o(&req)
		}
		seen := map[string]bool{}
		for {
			resp, err := c.Endpoints.Query(ctx, &req)
			if err != nil {
				yield(models.Endpoint{}, err)
				return
			}
			for _, ep := range resp.Results {
				if !yield(ep, nil) {
					return
				}
			}
			next := ""
			if pc := resp.PaginationContext; pc != nil && pc.NextToken != nil {
				next = *pc.NextToken
			}
			if next == "" || seen[next] {
				return
			}
			seen[next] = true
			pc := models.PaginationRequestContext{}
			if req.PaginationContext != nil {
				pc = *req.PaginationContext
			}
			pc.NextToken = &next
			req.PaginationContext = &pc
		}
	}
}

// ErrNotFound is returned by the helpers that look up one resource when it does not exist.
var ErrNotFound = errors.New("portos: not found")

// GetEndpoint returns one endpoint by its full ID, with its attribute state when withAttributes.
func (c *Client) GetEndpoint(ctx context.Context, id string, withAttributes bool) (*models.Endpoint, error) {
	if !withAttributes {
		ep, err := c.Endpoints.Get(ctx, &api.GetEndpointParams{ID: id})
		if IsStatus(err, http.StatusNotFound) {
			return nil, fmt.Errorf("%w: endpoint %s: %w", ErrNotFound, id, err)
		}
		return ep, err
	}
	p := &api.ListEndpointsParams{ID: &id, Expand: []models.ListEndpointsExpandItem{models.ListEndpointsExpandItemInterfacesAttributes}}
	resp, err := c.Endpoints.List(ctx, p)
	if err != nil {
		return nil, err
	}
	for i := range resp.Results {
		if resp.Results[i].ID == id {
			return &resp.Results[i], nil
		}
	}
	return nil, fmt.Errorf("%w: endpoint %s", ErrNotFound, id)
}

// ReadAttributes returns the reported attribute state of an endpoint.
func (c *Client) ReadAttributes(ctx context.Context, endpointID string) ([]models.AttributeState, error) {
	ep, err := c.GetEndpoint(ctx, endpointID, true)
	if err != nil {
		return nil, err
	}
	return ep.Attributes, nil
}

// ReadAttribute returns one attribute of an endpoint, e.g.
//
//	st, err := client.ReadAttribute(ctx, id, power.Namespace, power.AttributePower)
//	v, err := power.DecodePower(st.Value)
func (c *Client) ReadAttribute(ctx context.Context, endpointID, namespace, name string) (*models.AttributeState, error) {
	attrs, err := c.ReadAttributes(ctx, endpointID)
	if err != nil {
		return nil, err
	}
	if a := FindAttribute(attrs, namespace, name); a != nil {
		return a, nil
	}
	return nil, fmt.Errorf("%w: attribute %s/%s on %s", ErrNotFound, namespace, name, endpointID)
}

// FindAttribute returns the attribute with namespace and name, or nil.
func FindAttribute(attrs []models.AttributeState, namespace, name string) *models.AttributeState {
	for i := range attrs {
		if attrs[i].Namespace == namespace && attrs[i].Name == name {
			return &attrs[i]
		}
	}
	return nil
}

// ResourceID is a parsed principal-scoped resource ID,
// "<namespace>/<principalType>/<principalId>/<collection>/<id>", e.g.
// "port1/principals/abc/subscriptions/def".
type ResourceID struct {
	Namespace     string
	PrincipalType string
	PrincipalID   string
	Collection    string
	ID            string
}

// ParseResourceID splits a full resource ID into its parts.
func ParseResourceID(s string) (ResourceID, error) {
	parts := strings.Split(s, "/")
	if len(parts) != 5 {
		return ResourceID{}, fmt.Errorf("portos: %q is not <namespace>/<principalType>/<principalId>/<collection>/<id>", s)
	}
	for _, p := range parts {
		if p == "" {
			return ResourceID{}, fmt.Errorf("portos: %q has an empty segment", s)
		}
	}
	return ResourceID{Namespace: parts[0], PrincipalType: parts[1], PrincipalID: parts[2], Collection: parts[3], ID: parts[4]}, nil
}

// String joins the parts back into the full ID.
func (r ResourceID) String() string {
	return strings.Join([]string{r.Namespace, r.PrincipalType, r.PrincipalID, r.Collection, r.ID}, "/")
}

// ListSubscriptions iterates over the caller's subscriptions.
func (c *Client) ListSubscriptions(ctx context.Context) iter.Seq2[models.Subscription, error] {
	return c.Subscriptions.ListAll(ctx, nil)
}

// UpsertSubscription creates a subscription (sub.ID unset) or replaces one. Replacing needs the
// current etag; when etag is empty it is read first.
func (c *Client) UpsertSubscription(ctx context.Context, sub models.SubscriptionInput, etag string) (*models.Subscription, error) {
	var p *api.UpsertSubscriptionParams
	if sub.ID != nil && *sub.ID != "" {
		if etag == "" {
			cur, err := c.GetSubscription(ctx, *sub.ID)
			if err != nil {
				return nil, err
			}
			etag = cur.Etag
		}
		t := models.EntityTagCondition(etag)
		p = &api.UpsertSubscriptionParams{IfMatch: &t}
	}
	return c.Subscriptions.Upsert(ctx, p, &models.UpsertSubscriptionRequest{Subscription: sub})
}

// GetSubscription returns one subscription by its full ID.
func (c *Client) GetSubscription(ctx context.Context, id string) (*models.Subscription, error) {
	r, err := ParseResourceID(id)
	if err != nil {
		return nil, err
	}
	return c.Subscriptions.Get(ctx, &api.GetSubscriptionParams{Namespace: r.Namespace, PrincipalType: r.PrincipalType, PrincipalID: r.PrincipalID, SubscriptionID: r.ID})
}

// DeleteSubscription deletes one subscription by its full ID. When etag is empty the current
// etag is read first.
func (c *Client) DeleteSubscription(ctx context.Context, id, etag string) error {
	r, err := ParseResourceID(id)
	if err != nil {
		return err
	}
	if etag == "" {
		cur, err := c.GetSubscription(ctx, id)
		if err != nil {
			return err
		}
		etag = cur.Etag
	}
	return c.Subscriptions.Delete(ctx, &api.DeleteSubscriptionParams{Namespace: r.Namespace, PrincipalType: r.PrincipalType, PrincipalID: r.PrincipalID, SubscriptionID: r.ID, IfMatch: models.EntityTagCondition(etag)})
}

// DeleteSimulator deletes a simulator by ID. When etag is empty the current etag is read first.
func (c *Client) DeleteSimulator(ctx context.Context, id, etag string) error {
	if etag == "" {
		sim, err := c.EndpointSimulators.Get(ctx, &api.GetSimulatorParams{ID: id})
		if err != nil {
			return err
		}
		etag = sim.Etag
	}
	return c.EndpointSimulators.Delete(ctx, &api.DeleteSimulatorParams{ID: id, IfMatch: models.EntityTagCondition(etag)})
}
