package ifunny

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/open-ifunny/ifunny-go/compose"
	"github.com/sirupsen/logrus"
)

const (
	// DefaultAPIRoot is the production iFunny API base URL used by clients
	// constructed without WithAPIRoot.
	//
	// The live app talks to api.ifnapp.com; the legacy api.ifunny.mobi edge
	// stopped activating freshly-minted basic tokens around 2026-07-25 —
	// requests authenticated with a newly-primed token get an empty HTTP 200
	// (content-length 0) there, while already-aged tokens still resolve. Fresh
	// tokens (what GenerateBasic + PrimeBasic produce on every run) only
	// activate against api.ifnapp.com, so that is now the default. Callers that
	// still need the legacy host can override with WithAPIRoot.
	DefaultAPIRoot = "https://api.ifnapp.com/v4"

	projectID = "iFunny"

	LogLevel = logrus.InfoLevel
)

// Option configures a Client at construction time. Options are applied before
// any network call the constructor makes (e.g. MakeClient's /account fetch),
// so WithHTTPClient also governs the initial login request.
type Option func(*Client)

// WithHTTPClient sets the underlying *http.Client used for all iFunny API
// requests. When passed multiple times the last call wins.
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) {
		c.http = h
	}
}

// WithAPIRoot overrides the base URL used for iFunny API requests. Useful for
// pointing a client at an httptest.NewServer in unit tests, or at a staging
// environment. Any trailing slash is trimmed so callers may pass either form.
// When passed multiple times the last call wins; the default is DefaultAPIRoot.
func WithAPIRoot(root string) Option {
	return func(c *Client) {
		c.apiRoot = strings.TrimRight(root, "/")
	}
}

// WithLogger sets the logrus.Logger used by the client. When not supplied
// the client uses a logrus.New() logger configured with a JSON formatter at
// LogLevel. When passed multiple times the last call wins.
func WithLogger(log *logrus.Logger) Option {
	return func(c *Client) {
		c.log = log
	}
}

func newClient(authorization string, ua UserAgent, opts ...Option) *Client {
	log := logrus.New()
	log.SetFormatter(&logrus.JSONFormatter{})
	log.SetLevel(LogLevel)
	c := &Client{
		userAgent:     ua.String(),
		authorization: authorization,
		http:          http.DefaultClient,
		apiRoot:       DefaultAPIRoot,
		log:           log,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// MakeClient constructs an authenticated client using a bearer token. It fetches
// the authenticated user's account data and stores it in the returned client's
// Self field. Returns an error if authentication fails or the account fetch fails.
// The ctx governs the initial /account fetch.
func MakeClient(ctx context.Context, bearer string, ua UserAgent, opts ...Option) (*Client, error) {
	client := newClient("bearer "+bearer, ua, opts...)
	client.bearer = bearer

	self, err := client.GetUser(ctx, compose.UserAccount())
	if err != nil {
		return nil, err
	}

	client.Self = self
	return client, nil
}

// MakeClientBasic builds a client that authenticates with a primed basic token
// (Authorization: Basic <basic>). Unlike MakeClient it does not fetch /account
// (a basic token can't), so Self is nil. Chat requires a bearer and does not
// work on a basic client. Call (*Client).PrimeBasic once on a freshly generated
// token before making other requests.
func MakeClientBasic(basic string, ua UserAgent, opts ...Option) (*Client, error) {
	return newClient("Basic "+basic, ua, opts...), nil
}

// Client is an authenticated iFunny API client. It holds authentication state
// (bearer token or basic auth), user-agent information, and the authenticated user's
// account data (Self). Use MakeClient or MakeClientBasic to construct; pass
// WithLogger or WithHTTPClient to override defaults.
type Client struct {
	bearer, userAgent string
	authorization     string
	http              *http.Client
	apiRoot           string
	log               *logrus.Logger

	Self *User
}

// APIError represents an HTTP error returned by the iFunny API. It is returned
// wrapped in an error by request methods; use AsAPIError to unwrap it.
type APIError struct {
	Kind        string `json:"error"`
	Description string `json:"error_description"`
	Status      int    `json:"status"`
}

// Error returns a human-readable error message for the API error.
func (e APIError) Error() string {
	return fmt.Sprintf("HTTP %d: %s: %s", e.Status, e.Kind, e.Description)
}

// AsAPIError unwraps err into an *APIError. The client returns API errors
// as *APIError, so use this rather than asserting on the value type.
func AsAPIError(err error) (*APIError, bool) {
	apiErr := new(APIError)
	if errors.As(err, &apiErr) {
		return apiErr, true
	}
	return nil, false
}

// UndecipherableError is returned when the API answers with a non-error status
// (< 400) but a body that can't be decoded into the expected JSON shape — an
// empty 200, an HTML/plaintext error page, a truncated response, etc. Unlike
// APIError (a structured error the API deliberately returned), this is a body
// we couldn't make sense of, so it carries the raw body verbatim for
// diagnosis. Use AsUndecipherableError to unwrap it.
type UndecipherableError struct {
	Status int    // HTTP status of the response (< 400)
	Body   string // the raw, undecoded response body
	Err    error  // the underlying decode error (e.g. json.SyntaxError)
}

// Error returns a human-readable message including the raw body.
func (e *UndecipherableError) Error() string {
	return fmt.Sprintf("HTTP %d: undecipherable response body (%d bytes): %s: %s",
		e.Status, len(e.Body), e.Err, strings.TrimSpace(e.Body))
}

// Unwrap exposes the underlying decode error so errors.Is/As can match it.
func (e *UndecipherableError) Unwrap() error { return e.Err }

// AsUndecipherableError unwraps err into an *UndecipherableError, mirroring
// AsAPIError.
func AsUndecipherableError(err error) (*UndecipherableError, bool) {
	undec := new(UndecipherableError)
	if errors.As(err, &undec) {
		return undec, true
	}
	return nil, false
}

func request(ctx context.Context, apiRoot string, desc compose.Request, header http.Header, client *http.Client) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, desc.Method, apiRoot+desc.Path, desc.Body)
	if err != nil {
		return nil, err
	}
	request.Header = header
	for k, vs := range desc.Header {
		for _, v := range vs {
			request.Header.Add(k, v)
		}
	}
	request.URL.RawQuery = desc.Query.Encode()

	r, err := client.Do(request)
	if err != nil {
		return nil, err
	}

	if r.StatusCode >= 400 {
		defer r.Body.Close()
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, fmt.Errorf("failed collecting HTTP error: %s", err)
		}

		apiErr := new(APIError)
		if err := json.Unmarshal(b, apiErr); err != nil {
			// Body isn't a structured API error (empty, plain text, etc.);
			// surface the status and raw body without parsing around it.
			return nil, fmt.Errorf("HTTP %d: %s", r.StatusCode, strings.TrimSpace(string(b)))
		}

		return nil, apiErr
	}

	return r, nil
}

func (client *Client) header() http.Header {
	return http.Header{
		"authorization":     []string{client.authorization},
		"user-agent":        []string{client.userAgent},
		"ifunny-project-id": []string{projectID},
	}
}

// RequestJSON executes a composed API request and unmarshals the response body
// into output as JSON. Returns errors from the network request or JSON decoding.
// API errors (HTTP >= 400) are returned as *APIError wrapped in error. The ctx
// governs the underlying HTTP request and is honored for cancellation/deadlines.
func (client *Client) RequestJSON(ctx context.Context, desc compose.Request, output any) error {
	traceID := uuid.New().String()
	log := client.log.WithFields(logrus.Fields{
		"trace_id": traceID,
		"path":     desc.Path,
		"method":   desc.Method,
		"query":    desc.Query.Encode(),
		"has_body": desc.Body != nil,
	},
	)

	log.Trace("make request")
	response, err := request(ctx, client.apiRoot, desc, client.header(), client.http)
	if err != nil {
		log.Error(err)
		return err
	}
	defer response.Body.Close()

	log.Trace(fmt.Sprintf("got response %s", response.Status))
	bodyBytes, err := io.ReadAll(response.Body)
	if err != nil {
		log.Error(err)
		return err
	}

	log.Trace(fmt.Sprintf("got response body %s", string(bodyBytes)))
	if err := json.Unmarshal(bodyBytes, output); err != nil {
		log.Error(err)
		return &UndecipherableError{
			Status: response.StatusCode,
			Body:   string(bodyBytes),
			Err:    err,
		}
	}

	return nil
}
