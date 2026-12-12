// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package entra

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// A refused exchange names the status and a recognised OAuth error code; any other code, and the description,
// stay out of the error.
func TestExchangeErrorNamesOnlyARecognisedCode(t *testing.T) {
	const remote = "attacker-chosen text Bearer eyJsecret"
	for _, tc := range []struct{ body, want string }{
		{`{"error":"invalid_client","error_description":"` + remote + `"}`, "answered 401 (invalid_client)"},
		{`{"error":"` + remote + `","error_description":"` + remote + `"}`, "answered 401 (unrecognised)"},
		{`not json ` + remote, "answered 401 (unrecognised)"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(tc.body))
		}))
		authority, _ := url.Parse(srv.URL)
		_, _, err := Exchange(context.Background(), srv.Client(), authority, "tenant-1", "client-1", "scope", "assertion")
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "attacker") || strings.Contains(err.Error(), "eyJ") {
			t.Errorf("body %q: error %v, want %q and no remote text", tc.body, err, tc.want)
		}
	}
}

// ExchangeSecret posts the secret in the form body, never in the URL, and returns the token and its life.
func TestExchangeSecretSendsTheSecretInTheBody(t *testing.T) {
	var gotPath, gotQuery string
	var gotForm url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotPath, gotQuery, gotForm = r.URL.Path, r.URL.RawQuery, r.PostForm
		_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":3600}`))
	}))
	defer srv.Close()
	authority, _ := url.Parse(srv.URL)
	tok, ttl, err := ExchangeSecret(context.Background(), srv.Client(), authority, "tenant-1", "client-1", "scope-1", "secret-1")
	if err != nil || tok != "tok" || ttl != time.Hour {
		t.Fatalf("got %q %v %v", tok, ttl, err)
	}
	if gotPath != "/tenant-1/oauth2/v2.0/token" || gotQuery != "" {
		t.Errorf("request URL = %s?%s", gotPath, gotQuery)
	}
	want := map[string]string{"client_id": "client-1", "scope": "scope-1", "grant_type": "client_credentials", "client_secret": "secret-1"}
	if len(gotForm) != len(want) {
		t.Errorf("form = %v", gotForm)
	}
	for k, v := range want {
		if gotForm.Get(k) != v {
			t.Errorf("form %s = %q, want %q", k, gotForm.Get(k), v)
		}
	}
}

// A non-200 answer to either exchange is a *TokenError with the same text as always.
func TestExchangeSecretRefusalIsATokenError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_client","error_description":"remote text"}`))
	}))
	defer srv.Close()
	authority, _ := url.Parse(srv.URL)
	for name, call := range map[string]func() error{
		"secret": func() error {
			_, _, err := ExchangeSecret(context.Background(), srv.Client(), authority, "t", "c", "s", "secret-1")
			return err
		},
		"assertion": func() error {
			_, _, err := Exchange(context.Background(), srv.Client(), authority, "t", "c", "s", "assertion-1")
			return err
		},
	} {
		err := call()
		var te *TokenError
		if !errors.As(err, &te) || te.Status != 401 || te.Code != "invalid_client" {
			t.Fatalf("%s: error %v, want a *TokenError 401 invalid_client", name, err)
		}
		if err.Error() != "the Entra token endpoint answered 401 (invalid_client)" || strings.Contains(err.Error(), "remote") {
			t.Errorf("%s: text %q", name, err.Error())
		}
	}
}

// A transport error stays inspectable through %w.
func TestExchangeSecretTransportErrorIsWrapped(t *testing.T) {
	authority, _ := url.Parse("http://127.0.0.1:1") // nothing listens on port 1
	_, _, err := ExchangeSecret(context.Background(), &http.Client{}, authority, "t", "c", "s", "secret-1")
	var ue *url.Error
	if !errors.As(err, &ue) {
		t.Fatalf("error %v does not wrap a *url.Error", err)
	}
}

// A 200 answer that is not a usable token is ErrNoUsableToken with the text it always had, and never echoes the
// answer.
func TestExchangeSecretRefusesAnUnusableAnswer(t *testing.T) {
	for _, body := range []string{`not json secret-remote-text`, `{"access_token":"a b","expires_in":3600}`, `{"access_token":"ab\r\nX: y","expires_in":3600}`,
		`{"access_token":"ab\u0001","expires_in":3600}`, `{"access_token":"tok","expires_in":0}`, `{"access_token":"tok","expires_in":-5}`,
		`{"access_token":"tok","expires_in":9223372036854775807}`, `{"access_token":"tok","expires_in":"9223372036854775807"}`, `{"access_token":"","expires_in":3600}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
		authority, _ := url.Parse(srv.URL)
		_, _, err := ExchangeSecret(context.Background(), srv.Client(), authority, "t", "c", "s", "secret-1")
		srv.Close()
		if !errors.Is(err, ErrNoUsableToken) || err.Error() != "the Entra token endpoint returned no usable access token" {
			t.Errorf("body %q: error %v, want ErrNoUsableToken", body, err)
		}
	}
}

// A body that stops after the headers is a transport error, not ErrNoUsableToken.
func TestExchangeSecretBodyTimeoutIsATransportError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	authority, _ := url.Parse(srv.URL)
	hc := srv.Client()
	hc.Timeout = 100 * time.Millisecond
	_, _, err := ExchangeSecret(context.Background(), hc, authority, "t", "c", "s", "secret-1")
	var ne net.Error
	if err == nil || errors.Is(err, ErrNoUsableToken) || !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("error %v, want a wrapped timeout that is not ErrNoUsableToken", err)
	}
}

// lateBody ends cleanly, with a complete answer, only after the request's context has expired.
type lateBody struct {
	ctx  context.Context
	data *strings.Reader
}

func (b *lateBody) Read(p []byte) (int, error) {
	<-b.ctx.Done()
	return b.data.Read(p)
}
func (*lateBody) Close() error { return nil }

// A 200 whose body ends cleanly after the request context expired is a transport error, not an answer: even a
// complete token is not handed out, and the error is not ErrNoUsableToken.
func TestExchangeSecretBodyEndingAfterTheDeadlineIsATransportError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{}, Request: r,
			Body: &lateBody{ctx: r.Context(), data: strings.NewReader(`{"access_token":"tok","expires_in":3600}`)},
		}, nil
	})}
	authority, _ := url.Parse("https://login.example.test")
	tok, _, err := ExchangeSecret(ctx, hc, authority, "t", "c", "s", "secret-1")
	var te *transportError
	if err == nil || tok != "" || errors.Is(err, ErrNoUsableToken) || !errors.As(err, &te) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("token %q, error %v, want a transport error wrapping the deadline and no token", tok, err)
	}
}

type sentinelBody struct{ sent bool }

var errSentinel = errors.New("SENTINEL-REMOTE-TEXT secret-looking-value")

func (b *sentinelBody) Read(p []byte) (int, error) {
	if b.sent {
		return 0, errSentinel
	}
	b.sent = true
	return copy(p, `{"access_token":"tok",`), nil
}
func (*sentinelBody) Close() error { return nil }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A transport or body-read failure carries no text the remote chose in its message, and stays classifiable.
func TestExchangeTransportErrorsCarryNoRemoteText(t *testing.T) {
	authority, _ := url.Parse("https://login.example.test")
	bodyFail := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: &sentinelBody{}}, nil
	})}
	dialFail := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errSentinel })}
	for name, hc := range map[string]*http.Client{"body read": bodyFail, "round trip": dialFail} {
		for caller, call := range map[string]func() error{
			"assertion": func() error {
				_, _, err := Exchange(context.Background(), hc, authority, "t", "c", "s", "assertion-1")
				return err
			},
			"secret": func() error {
				_, _, err := ExchangeSecret(context.Background(), hc, authority, "t", "c", "s", "secret-1")
				return err
			},
		} {
			err := call()
			if err == nil || strings.Contains(err.Error(), "SENTINEL") || strings.Contains(err.Error(), "secret-looking") {
				t.Errorf("%s/%s: message %q carries the remote text", name, caller, err)
			}
			if !errors.Is(err, errSentinel) {
				t.Errorf("%s/%s: errors.Is no longer finds the cause in %v", name, caller, err)
			}
			if errors.Is(err, ErrNoUsableToken) {
				t.Errorf("%s/%s: a transport failure reads as a bad answer", name, caller)
			}
		}
	}
	var te *transportError
	if _, _, err := Exchange(context.Background(), dialFail, authority, "t", "c", "s", "a"); !errors.As(err, &te) {
		t.Errorf("errors.As does not find the wrapper in %v", err)
	}
}

// An answer over the size cap is refused whole, even when a complete object comes first.
func TestExchangeSecretRefusesAnOversizeAnswer(t *testing.T) {
	const object = `{"access_token":"tok","expires_in":3600}`
	for _, tc := range []struct {
		name string
		size int
		ok   bool
	}{{"at the cap", maxResponseBytes, true}, {"one byte over", maxResponseBytes + 1, false}, {"padded far over", maxResponseBytes + 4096, false}} {
		body := object + strings.Repeat(" ", tc.size-len(object))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
		authority, _ := url.Parse(srv.URL)
		tok, _, err := ExchangeSecret(context.Background(), srv.Client(), authority, "t", "c", "s", "secret-1")
		srv.Close()
		if tc.ok != (err == nil) || (!tc.ok && !errors.Is(err, ErrNoUsableToken)) || (tc.ok && tok != "tok") {
			t.Errorf("%s: token %q error %v", tc.name, tok, err)
		}
	}
}

type sentinelTimeout struct{}

func (sentinelTimeout) Error() string   { return "SENTINEL-REMOTE-TEXT timeout" }
func (sentinelTimeout) Timeout() bool   { return true }
func (sentinelTimeout) Temporary() bool { return false }

// The message names what failed in fixed words and never the cause's own text.
func TestExchangeTransportErrorNamesItsKind(t *testing.T) {
	authority, _ := url.Parse("https://login.example.test")
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"refused", errSentinel, "(connection failed)"},
		{"net timeout", sentinelTimeout{}, "(timed out)"},
		{"deadline", fmt.Errorf("SENTINEL-REMOTE-TEXT: %w", context.DeadlineExceeded), "(timed out)"},
		{"unknown authority", x509.UnknownAuthorityError{}, "(certificate not trusted)"},
		{"hostname", x509.HostnameError{Host: "SENTINEL-REMOTE-TEXT"}, "(certificate not trusted)"},
		{"verification", &tls.CertificateVerificationError{Err: errSentinel}, "(certificate not trusted)"},
	} {
		hc := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, tc.err })}
		for caller, call := range map[string]func() error{
			"assertion": func() error {
				_, _, err := Exchange(context.Background(), hc, authority, "t", "c", "s", "a")
				return err
			},
			"secret": func() error {
				_, _, err := ExchangeSecret(context.Background(), hc, authority, "t", "c", "s", "s")
				return err
			},
		} {
			err := call()
			if err == nil || !strings.HasSuffix(err.Error(), tc.want) || strings.Contains(err.Error(), "SENTINEL") || strings.Contains(err.Error(), "secret-looking") {
				t.Errorf("%s/%s: message %q, want it to end %q with no cause text", tc.name, caller, err, tc.want)
			}
		}
	}
	// A body that fails after the headers names its kind too.
	bodyFail := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: &sentinelBody{}}, nil
	})}
	if _, _, err := Exchange(context.Background(), bodyFail, authority, "t", "c", "s", "a"); err == nil || !strings.HasSuffix(err.Error(), "(connection failed)") {
		t.Errorf("body read: message %v", err)
	}
}
