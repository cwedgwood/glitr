// Package applianceclient is a Go client for the glitr appliance's REST API.
//
// It encodes requests, decodes responses, and turns an error body into an
// [Error]. It does not retry, authenticate or time out: supply an [http.Client]
// that does what the deployment needs.
//
// The types are copies of the appliance's, so that this imports nothing from
// the server. The wire format is the contract: fields are added, not repurposed.
package applianceclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// APIPrefix is the version this client speaks. Every path is relative to it.
const APIPrefix = "/v1"

// maxErrorBody bounds a message made of a body that is not the appliance's, such
// as a proxy's.
const maxErrorBody = 64 << 10

// maxResultBody bounds what is read of a health report or a failure, and what is
// read past the end of a result. The first two can have a line for each volume.
const maxResultBody = 8 << 20

// Kind is the namespace an object's name is in. A volume and a snapshot may have
// the same name.
type Kind string

const (
	KindVolume   Kind = "volume"
	KindSnapshot Kind = "snapshot"
)

// Object is a volume or a snapshot. Its name and its UUID both work wherever one
// is asked for. The WWN is what an initiator identifies the device by, and does
// not change with the name.
type Object struct {
	UUID      string `json:"uuid"`
	Name      string `json:"name"`
	Kind      Kind   `json:"kind"`
	WWN       string `json:"wwn"`
	Capacity  int64  `json:"capacity"`
	BlockSize int    `json:"block_size"`
	Created   string `json:"created"`
	// State is "ready", or says what is wrong with the backing file: "missing" or
	// "truncated".
	State string `json:"state"`
	// Source is the UUID of the object this was copied from, if any.
	Source string `json:"source,omitempty"`
}

// Bindings are the identities that let an initiator log in as a host.
type Bindings struct {
	IQNs []string `json:"iqns,omitempty"`
}

// Host is an initiator. It may have no bindings yet.
type Host struct {
	UUID     string   `json:"uuid"`
	Name     string   `json:"name"`
	Bindings Bindings `json:"bindings"`
}

// Portal is one address the target listens on.
type Portal struct {
	IP   string `json:"ip"`
	Port int    `json:"port"`
}

// ConnInfo is what an initiator needs to reach a mapped volume.
type ConnInfo struct {
	TargetIQN string   `json:"target_iqn"`
	Portals   []Portal `json:"portals"`
	LUN       int      `json:"lun"`
	Wwid      string   `json:"wwid"`
}

// Connection is one object exported to one host at one LUN.
type Connection struct {
	Object     string `json:"object"`
	ObjectKind Kind   `json:"object_kind"`
	ObjectUUID string `json:"object_uuid"`
	Host       string `json:"host"`
	HostUUID   string `json:"host_uuid"`
	LUN        int    `json:"lun"`
	TargetIQN  string `json:"target_iqn"`
	Wwid       string `json:"wwid"`
}

// Health is what the appliance says about itself. An empty field means that there
// is nothing to report.
type Health struct {
	// Status is "ok", "warning" or "degraded". Of the fields below, Error comes
	// with "degraded", and QuarantinedVolumeDirs, DBBackupFailing,
	// AttributeDrift and the two about flags can be set while it is "ok".
	Status string `json:"status"`
	// Error is why the last change to the kernel failed.
	Error string `json:"error,omitempty"`
	// QuarantinedVolumeDirs had no record at startup, and were set aside.
	QuarantinedVolumeDirs []string `json:"quarantined_volume_dirs,omitempty"`
	// PRUnbound names saved reservations that are not in effect, and live ones
	// that were not saved.
	PRUnbound []string `json:"pr_unbound,omitempty"`
	// PRStranded names reservations in effect that their holder can't release.
	PRStranded []string `json:"pr_stranded,omitempty"`
	// PRCheckedAt is when those two were last worked out (RFC 3339), or empty if
	// they never were.
	PRCheckedAt string `json:"pr_checked_at,omitempty"`
	// PRStrandUndecided comes only from older appliances. It is not a fault.
	PRStrandUndecided []string `json:"pr_strand_undecided,omitempty"`
	// ClearInProgress names the object whose reservation is being cleared. No
	// host is given it meanwhile.
	ClearInProgress string `json:"clear_in_progress,omitempty"`
	// Withheld names the objects that no host is given until a clear of their
	// reservation succeeds, because one failed.
	Withheld []string `json:"withheld_after_failed_clear,omitempty"`
	// PRHeld names each object that no host is given because its saved
	// reservation was not restored, or may not have been, and says why. Clearing
	// its reservation brings it back without one.
	PRHeld []string `json:"pr_held,omitempty"`
	// StorageMissing and StorageTruncated name the objects no host is given
	// because their backing file is gone, or shorter than recorded.
	StorageMissing   []string `json:"storage_missing,omitempty"`
	StorageTruncated []string `json:"storage_truncated,omitempty"`
	// Unavailable has the objects that the last five name, and says which they are:
	// a volume and a snapshot can have the same name. Look for the UUID in it. An
	// object is in it once for each reason. Older appliances don't send it, so if it
	// is empty and one of those five is not, only the name is known.
	Unavailable []UnavailableObject `json:"unavailable,omitempty"`
	// DBBackupFailing says why the database can't be backed up. Only the
	// database says which data is which volume, so act on this before it is
	// lost.
	DBBackupFailing string `json:"db_backup_failing,omitempty"`
	// AttributeDrift names settings the kernel did not take.
	AttributeDrift []string `json:"attribute_drift,omitempty"`
	// PortalFlagIgnored and IQNFlagIgnored say that -portals or -iqn disagrees
	// with the database, which wins.
	PortalFlagIgnored string `json:"portal_flag_ignored,omitempty"`
	IQNFlagIgnored    string `json:"iqn_flag_ignored,omitempty"`
}

// UnavailableObject is an object that no host is given for now.
type UnavailableObject struct {
	Kind Kind   `json:"kind"`
	UUID string `json:"uuid"`
	Name string `json:"name"`
	// Condition is the JSON name of the Health field that names it too, such as
	// "pr_held".
	Condition string `json:"condition"`
	// Detail says why, if Condition alone doesn't.
	Detail string `json:"detail,omitempty"`
}

// Error is an HTTP failure, as opposed to a transport failure. Branch on Code, or
// on StatusCode if it is empty because the answer is not the appliance's. The
// wording of Message can change.
type Error struct {
	StatusCode int
	Code       string
	Message    string
	// Warning says what a call that failed did to a reservation. A change can be
	// durable, and the fence gone, before what follows fails, and repeating the
	// call then succeeds without a warning.
	Warning string
}

func (e *Error) Error() string {
	code := ""
	if e.Code != "" {
		code = e.Code + ", "
	}
	s := fmt.Sprintf("appliance: %s (%sHTTP %d)", e.Message, code, e.StatusCode)
	if e.Warning != "" {
		s += " [WARNING: " + e.Warning + "]"
	}
	return s
}

// IsCode reports whether err is an appliance error with the given code.
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

// Error codes the appliance sends. A newer one can send others.
const (
	CodeNotFound              = "not_found"
	CodeAlreadyExists         = "already_exists"
	CodeConfigurationMismatch = "configuration_mismatch"
	CodeResourceConnected     = "resource_connected"
	CodeLUNConflict           = "lun_conflict"
	CodeInvalidInput          = "invalid_input"
	CodeUnsupportedState      = "unsupported_state"
	CodeReconcileFailed       = "reconcile_failed"
	CodeInternal              = "internal"
	CodeNameTaken             = "name_taken"
	CodeLUNRequired           = "lun_required"
	CodeMethodNotAllowed      = "method_not_allowed"
	// CodeClearUnverified means that a clear could not show the reservation to be
	// gone.
	CodeClearUnverified = "clear_unverified"
	// CodeFenceDropped means that a clear failed after the reservation was
	// released, so the object is not fenced.
	CodeFenceDropped = "fence_dropped"
	// CodeFenceUnknown means that a clear failed, and that whether the object is
	// still fenced could not be established.
	CodeFenceUnknown = "fence_unknown"
	// CodeReservationHeld means that the object is offline because a reservation
	// it had may not be in force. Retrying does not help: see Health.PRHeld.
	CodeReservationHeld = "reservation_held"
	// CodeRequestAbandoned means that the appliance took the caller to be gone
	// before the operation could start, and changed nothing.
	CodeRequestAbandoned = "request_abandoned"
)

// Client talks to one appliance.
//
// A call that fails because its context ended, or without an answer, may still have
// been carried out. The appliance drops a request that is waiting when it sees that
// the caller has gone, but not one that has started. Repeat the call, or look at the
// state, before relying on either.
type Client struct {
	endpoint *url.URL
	http     *http.Client
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient supplies the http.Client to use instead of
// [http.DefaultClient], which has no timeout. Only a GET follows redirects,
// whatever h says.
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) {
		if h != nil {
			c.http = h
		}
	}
}

// New returns a client for the appliance at endpoint, e.g.
// "http://127.0.0.1:8080", without the version prefix.
func New(endpoint string, opts ...Option) (*Client, error) {
	if endpoint == "" {
		return nil, errors.New("applianceclient: empty endpoint")
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("applianceclient: bad endpoint %q: %w", endpoint, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("applianceclient: endpoint %q needs an http or https scheme", endpoint)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("applianceclient: endpoint %q has no host", endpoint)
	}
	// Only a literal slash separates; "%2F" is part of a segment.
	u.RawPath = strings.TrimRight(u.EscapedPath(), "/")
	if u.Path, err = url.PathUnescape(u.RawPath); err != nil {
		return nil, fmt.Errorf("applianceclient: bad endpoint %q: %w", endpoint, err)
	}
	c := &Client{endpoint: u, http: http.DefaultClient}
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

// url builds a request URL from path segments. RawPath keeps a separator in a
// segment escaped, and has to be the encoding of Path, or it is ignored.
func (c *Client) url(query url.Values, segments ...string) string {
	u := *c.endpoint
	path, raw := u.Path+APIPrefix, u.EscapedPath()+APIPrefix
	for _, seg := range segments {
		path += "/" + seg
		raw += "/" + url.PathEscape(seg)
	}
	u.Path, u.RawPath = path, raw
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}
	return u.String()
}

// do performs a request and decodes the response into out (which may be nil).
func (c *Client) do(ctx context.Context, method string, segments []string, query url.Values, body, out any) error {
	_, err := c.doStatus(ctx, method, segments, query, body, out)
	return err
}

// send performs a request. The caller closes the response's body.
func (c *Client) send(ctx context.Context, method string, segments []string, query url.Values, body any) (*http.Response, error) {
	// A server cleans these out of a path, and what is left names something else:
	// disconnecting the host ".." would delete the object.
	if slices.Contains(segments, ".") || slices.Contains(segments, "..") {
		return nil, fmt.Errorf("applianceclient: \".\" and \"..\" can't be names (%s %q)", method, segments)
	}
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("applianceclient: encoding request: %w", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url(query, segments...), rdr)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	hc := *c.http
	if method != http.MethodGet {
		// Following one can repeat a change somewhere else, or turn it into a GET,
		// whose answer then looks like success.
		hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return hc.Do(req)
}

// doStatus is do, and returns the HTTP status, which is how a create says
// whether it made something. out is filled in as far as possible on failure too.
func (c *Client) doStatus(ctx context.Context, method string, segments []string, query url.Values, body, out any) (int, error) {
	resp, err := c.send(ctx, method, segments, query, body)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxResultBody))
		if out != nil {
			_ = json.Unmarshal(raw, out) // it need not be the appliance's
		}
		e := errorFromBody(resp, raw)
		if rerr != nil {
			e.Message += " [the response broke off; " + maybeCut + "]"
		}
		return resp.StatusCode, e
	}
	what := method + " " + strings.Join(segments, "/")
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return resp.StatusCode, fmt.Errorf("applianceclient: decoding %s: %w", what, err)
		}
	}
	// Reading the rest shows whether it is all there, and lets the connection be
	// used again.
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, maxResultBody)); err != nil {
		return resp.StatusCode, fmt.Errorf("applianceclient: %s: HTTP %d, but the response broke off: %w",
			what, resp.StatusCode, err)
	}
	return resp.StatusCode, nil
}

// maybeCut is what to add to the message of a failure that was not read in full.
const maybeCut = "a fencing warning in it may be missing"

// errorFromBody builds an Error from a response and what was read of its body.
func errorFromBody(resp *http.Response, raw []byte) *Error {
	e := &Error{StatusCode: resp.StatusCode}
	var body struct {
		Error   string `json:"error"`
		Code    string `json:"code"`
		Warning string `json:"warning"`
	}
	if err := json.Unmarshal(raw, &body); err == nil && body.Error != "" {
		e.Message, e.Code, e.Warning = body.Error, body.Code, body.Warning
		return e
	}
	if len(raw) > maxErrorBody {
		const note = "... [response cut off; " + maybeCut + "]"
		e.Message = strings.TrimSpace(string(raw[:maxErrorBody-len(note)])) + note
		return e
	}
	e.Message = strings.TrimSpace(string(raw))
	if e.Message == "" {
		e.Message = resp.Status
	}
	return e
}

// --- health ---

// Health returns the appliance's health, whatever it is: "degraded" is not an
// error here, though the HTTP status is 503. An error means that there was no
// answer, or that it is not an appliance's.
func (c *Client) Health(ctx context.Context) (Health, error) {
	resp, err := c.send(ctx, http.MethodGet, []string{"health"}, nil, nil)
	if err != nil {
		return Health{}, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResultBody+1))
	if err != nil {
		return Health{}, fmt.Errorf("applianceclient: reading health: %w", err)
	}
	if len(raw) > maxResultBody {
		return Health{}, fmt.Errorf("applianceclient: reading health: HTTP %s with a body over %d bytes",
			resp.Status, maxResultBody)
	}

	var h Health
	if json.Unmarshal(raw, &h) == nil && isVerdict(resp.StatusCode, h.Status) {
		return h, nil
	}
	return Health{}, errorFromBody(resp, raw)
}

// isVerdict reports whether an HTTP status and health status are a pair the
// appliance sends. Other services answer with a "status" field too.
func isVerdict(code int, status string) bool {
	switch status {
	case "ok", "warning":
		return code == http.StatusOK
	case "degraded":
		return code == http.StatusServiceUnavailable
	}
	return false
}

// --- target ---

// Target is what an initiator logs in to for every connection.
type Target struct {
	TargetIQN string   `json:"target_iqn"`
	Portals   []Portal `json:"portals"`
}

// Target returns the target's IQN and the portals it listens on.
func (c *Client) Target(ctx context.Context) (Target, error) {
	var t Target
	err := c.do(ctx, http.MethodGet, []string{"target"}, nil, nil, &t)
	return t, err
}

// --- objects: volumes and snapshots ---

// CreateRequest asks for a volume or a snapshot.
type CreateRequest struct {
	Name string `json:"name"`
	// Size in bytes. The error for one that is not accepted says what is. Zero
	// with a Source means the source's size; a larger one grows the copy.
	Size int64 `json:"size,omitempty"`
	// BlockSize is fixed for the life of the object. Zero means the appliance's
	// default. Ignored with a Source, whose block size a copy keeps.
	BlockSize int `json:"block_size,omitempty"`
	// Source is what to copy, by name or uuid.
	Source string `json:"source,omitempty"`
	// SourceKind is the kind of Source. Empty means the other kind: a volume for
	// a snapshot, and a snapshot for a volume.
	SourceKind Kind `json:"source_kind,omitempty"`
}

func collection(k Kind) (string, error) {
	switch k {
	case KindVolume:
		return "volumes", nil
	case KindSnapshot:
		return "snapshots", nil
	}
	return "", fmt.Errorf("applianceclient: unknown kind %q (use %q or %q)", k, KindVolume, KindSnapshot)
}

// doObject is doStatus for a path below a kind's collection. An unknown kind is
// refused here: guessing one could act on a different object of the same name.
func (c *Client) doObject(ctx context.Context, method string, kind Kind, segments []string, body, out any) (int, error) {
	coll, err := collection(kind)
	if err != nil {
		return 0, err
	}
	return c.doStatus(ctx, method, append([]string{coll}, segments...), nil, body, out)
}

// CreateVolume creates a volume. created is false if there was already one of
// that name that matches the request, which is returned unchanged, so a create
// can be repeated. Its size is not compared, because it may have been resized.
func (c *Client) CreateVolume(ctx context.Context, req CreateRequest) (o Object, created bool, err error) {
	return c.create(ctx, KindVolume, req)
}

// CreateSnapshot captures a volume as a named snapshot. created has the same
// meaning as on [Client.CreateVolume].
func (c *Client) CreateSnapshot(ctx context.Context, req CreateRequest) (o Object, created bool, err error) {
	return c.create(ctx, KindSnapshot, req)
}

func (c *Client) create(ctx context.Context, kind Kind, req CreateRequest) (Object, bool, error) {
	var o Object
	code, err := c.doObject(ctx, http.MethodPost, kind, nil, req, &o)
	return o, code == http.StatusCreated, err
}

// List returns every object of a kind. An empty kind means volumes.
func (c *Client) List(ctx context.Context, kind Kind) ([]Object, error) {
	if kind == "" {
		kind = KindVolume
	}
	var out []Object
	_, err := c.doObject(ctx, http.MethodGet, kind, nil, nil, &out)
	return out, err
}

// Get returns one object by name, or by uuid.
func (c *Client) Get(ctx context.Context, kind Kind, ref string) (Object, error) {
	var o Object
	_, err := c.doObject(ctx, http.MethodGet, kind, []string{ref}, nil, &o)
	return o, err
}

// Rename changes an object's name. It is safe while the object is in use.
func (c *Client) Rename(ctx context.Context, kind Kind, ref, newName string) (Object, error) {
	var o Object
	_, err := c.doObject(ctx, http.MethodPatch, kind, []string{ref},
		map[string]string{"name": newName}, &o)
	return o, err
}

// Delete removes an object. Refused while it is connected.
func (c *Client) Delete(ctx context.Context, kind Kind, ref string) error {
	_, err := c.doObject(ctx, http.MethodDelete, kind, []string{ref}, nil, nil)
	return err
}

// ResizeResponse reports whether initiators must rescan to see the new size.
type ResizeResponse struct {
	RescanRequired bool `json:"rescan_required"`
}

// Resize grows an object. It can't shrink one.
func (c *Client) Resize(ctx context.Context, kind Kind, ref string, size int64) (ResizeResponse, error) {
	var r ResizeResponse
	_, err := c.doObject(ctx, http.MethodPost, kind, []string{ref, "resize"},
		map[string]int64{"size": size}, &r)
	return r, err
}

// ClearedReservation is what ClearReservation did. The reservation is described as
// it was read before it was dropped.
type ClearedReservation struct {
	Object string `json:"object"`
	// Held reports whether a reservation was in effect. Without HeldKnown it
	// says nothing: the state could not be read.
	Held      bool   `json:"held"`
	HeldKnown bool   `json:"held_known"`
	Holder    string `json:"holder,omitempty"`
	// ISID is the session the holder's registration was bound to. Empty means
	// that it was not bound to one.
	ISID string `json:"isid,omitempty"`
	Type string `json:"type,omitempty"`
	// SavedRecordDiscarded reports whether a saved record was removed. It would
	// have brought the reservation back.
	SavedRecordDiscarded bool `json:"saved_record_discarded"`
	// Warning says what the clear cost its users, or what to check after one that
	// failed. It is empty if there is nothing to say.
	Warning string `json:"warning,omitempty"`
}

// ClearReservation ends the SCSI-3 persistent reservation and all registrations
// on an object, and keeps the object, its data, its WWN and its connections.
// There need not be a reservation. confirm has to be the object's name.
//
// This drops fencing, so a person has to decide on it. The device disappears and
// returns, with I/O errors for whatever has it open.
//
// An error does not mean that nothing happened. Its code says what is known of
// the fence, and the result is filled in as far as the clear got.
func (c *Client) ClearReservation(ctx context.Context, kind Kind, ref, confirm string) (ClearedReservation, error) {
	var r ClearedReservation
	_, err := c.doObject(ctx, http.MethodPost, kind, []string{ref, "clear-reservation"},
		map[string]string{"confirm": confirm}, &r)
	return r, err
}

// --- hosts ---

// CreateHost registers a host. iqns may be empty, if they are not known yet.
// created is false if there was already a host of that name with those bindings.
func (c *Client) CreateHost(ctx context.Context, name string, iqns []string) (h Host, created bool, err error) {
	if iqns == nil {
		iqns = []string{}
	}
	var host Host
	code, err := c.doStatus(ctx, http.MethodPost, []string{"hosts"}, nil,
		map[string]any{"name": name, "iqns": iqns}, &host)
	return host, code == http.StatusCreated, err
}

// ListHosts returns every host.
func (c *Client) ListHosts(ctx context.Context) ([]Host, error) {
	var hs []Host
	err := c.do(ctx, http.MethodGet, []string{"hosts"}, nil, nil, &hs)
	return hs, err
}

// GetHost returns one host by name, or by uuid.
func (c *Client) GetHost(ctx context.Context, ref string) (Host, error) {
	var h Host
	err := c.do(ctx, http.MethodGet, []string{"hosts", ref}, nil, nil, &h)
	return h, err
}

// RenameHost changes a host's name, keeping its uuid, bindings and connections.
func (c *Client) RenameHost(ctx context.Context, ref, newName string) (Host, error) {
	var h Host
	err := c.do(ctx, http.MethodPatch, []string{"hosts", ref}, nil,
		map[string]string{"name": newName}, &h)
	return h, err
}

// HostResponse is a host whose bindings were changed. On failure only Warning can
// be set.
type HostResponse struct {
	Host Host `json:"host"`
	// Warning says what the change did to a reservation. An initiator that loses
	// its binding loses the reservation it holds.
	Warning string `json:"warning,omitempty"`
}

// SetBindings replaces all of a host's bindings. AddBindings and RemoveBindings
// can't drop one by accident.
func (c *Client) SetBindings(ctx context.Context, ref string, iqns []string) (HostResponse, error) {
	if iqns == nil {
		iqns = []string{}
	}
	var r HostResponse
	err := c.do(ctx, http.MethodPut, []string{"hosts", ref, "iqns"}, nil,
		map[string][]string{"iqns": iqns}, &r)
	return r, err
}

// AddBindings adds bindings without restating the ones already there.
func (c *Client) AddBindings(ctx context.Context, ref string, iqns []string) (HostResponse, error) {
	var r HostResponse
	err := c.do(ctx, http.MethodPatch, []string{"hosts", ref, "iqns"}, nil,
		map[string][]string{"add": iqns}, &r)
	return r, err
}

// RemoveBindings removes bindings. This can release a reservation: see
// [HostResponse].
func (c *Client) RemoveBindings(ctx context.Context, ref string, iqns []string) (HostResponse, error) {
	var r HostResponse
	err := c.do(ctx, http.MethodPatch, []string{"hosts", ref, "iqns"}, nil,
		map[string][]string{"remove": iqns}, &r)
	return r, err
}

// DeleteHost removes a host. Refused while it has connections.
func (c *Client) DeleteHost(ctx context.Context, ref string) error {
	return c.do(ctx, http.MethodDelete, []string{"hosts", ref}, nil, nil, nil)
}

// --- connections ---

// Connect exports an object to a host at a LUN, and returns what an initiator
// needs to reach it. created is false if it was already connected at that LUN.
//
// An error with CodeReservationHeld says whether the connection was recorded. If it
// was, the host is given the object once the reservation is restored or cleared.
func (c *Client) Connect(ctx context.Context, kind Kind, objectRef, hostRef string, lun int) (info ConnInfo, created bool, err error) {
	var ci ConnInfo
	code, err := c.doObject(ctx, http.MethodPost, kind, []string{objectRef, "connections"},
		map[string]any{"host": hostRef, "lun": lun}, &ci)
	return ci, code == http.StatusCreated, err
}

// DisconnectResponse is the result of a disconnect. On failure only Warning can
// be set.
type DisconnectResponse struct {
	Disconnected string `json:"disconnected,omitempty"`
	// Warning says what the disconnect did to a reservation the host held.
	Warning string `json:"warning,omitempty"`
}

// Disconnect withdraws an object from a host. Disconnecting something already
// disconnected succeeds.
func (c *Client) Disconnect(ctx context.Context, kind Kind, objectRef, hostRef string) (DisconnectResponse, error) {
	var r DisconnectResponse
	_, err := c.doObject(ctx, http.MethodDelete, kind,
		[]string{objectRef, "connections", hostRef}, nil, &r)
	return r, err
}

// ListConnections returns the connections of an object, of a host, or of both. An
// empty objectRef or hostRef means any.
//
// objectKind may be empty, unless a volume and a snapshot are both called
// objectRef.
func (c *Client) ListConnections(ctx context.Context, objectRef string, objectKind Kind, hostRef string) ([]Connection, error) {
	q := url.Values{}
	if objectRef != "" {
		q.Set("object", objectRef)
	}
	if objectKind != "" {
		q.Set("object_kind", string(objectKind))
	}
	if hostRef != "" {
		q.Set("host", hostRef)
	}
	var out []Connection
	err := c.do(ctx, http.MethodGet, []string{"connections"}, q, nil, &out)
	return out, err
}
