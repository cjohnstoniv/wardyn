// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"strconv"
	"strings"
	"testing"
)

func TestParse_UnsetMeansOff(t *testing.T) {
	for _, raw := range []string{"", "  \n"} {
		c, err := Parse(raw)
		if c != nil || err != nil {
			t.Fatalf("Parse(%q) = %v, %v; want nil, nil", raw, c, err)
		}
	}
}

func TestParse_AcceptsAWebhookChannel(t *testing.T) {
	c, err := Parse(`{"console_url":"https://wardyn.example.com","channels":[
		{"id":"sec-hook","type":"webhook","url":"https://hooks.example.com/a","hmac_secret":"k","bearer_token":"b"},
		{"id":"plain","type":"webhook","url":"http://hooks.example.com/b"}]}`)
	if err != nil {
		t.Fatalf("valid config refused: %v", err)
	}
	if len(c.Channels) != 2 || c.ConsoleURL != "https://wardyn.example.com" {
		t.Fatalf("parsed %+v", c)
	}
	// Plain HTTP is allowed there, and boot warns about it by channel id, never by url.
	if w := c.PlaintextWarnings(); len(w) != 1 || !strings.Contains(w[0], `"plain"`) || strings.Contains(w[0], "hooks.example.com") {
		t.Errorf("PlaintextWarnings = %q, want one naming the plain channel and no url", w)
	}
}

// TestParse_RefusalsNameTheRuleAndNeverAValue is the boot-refusal contract: each broken config is
// refused, the error names the channel id (where there is one) and the rule, and contains none of the
// secret-bearing substrings the operator typed.
func TestParse_RefusalsNameTheRuleAndNeverAValue(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		mustHave []string
		leaks    []string
	}{
		{"unimplemented type", `{"channels":[{"id":"chat","type":"pagerduty","url":"https://h.example.com/SECRETPATH"}]}`,
			[]string{`"chat"`, `"pagerduty"`}, []string{"SECRETPATH", "h.example.com"}},
		{"type that could be a secret is not echoed", `{"channels":[{"id":"chat","type":"TYPE-SECRET-VALUE","url":"https://h.example.com/x"}]}`,
			[]string{`"chat"`, "redacted"}, []string{"TYPE-SECRET-VALUE"}},
		{"bad url", `{"channels":[{"id":"hook","type":"webhook","url":"::not a url SECRETURL"}]}`,
			[]string{`"hook"`, "url"}, []string{"SECRETURL"}},
		{"non-http scheme", `{"channels":[{"id":"hook","type":"webhook","url":"ftp://h.example.com/SECRETPATH"}]}`,
			[]string{`"hook"`}, []string{"SECRETPATH", "h.example.com"}},
		{"plain http with hmac secret", `{"channels":[{"id":"hook","type":"webhook","url":"http://h.example.com/p","hmac_secret":"HMACSECRETVALUE"}]}`,
			[]string{`"hook"`, "https"}, []string{"HMACSECRETVALUE", "h.example.com"}},
		{"plain http with bearer token", `{"channels":[{"id":"hook","type":"webhook","url":"http://h.example.com/p","bearer_token":"BEARERSECRETVALUE"}]}`,
			[]string{`"hook"`, "https"}, []string{"BEARERSECRETVALUE", "h.example.com"}},
		{"plain http with userinfo", `{"channels":[{"id":"hook","type":"webhook","url":"http://user:PASSWORDVALUE@h.example.com/p"}]}`,
			[]string{`"hook"`, "https"}, []string{"PASSWORDVALUE", "h.example.com"}},
		{"plain http with query", `{"channels":[{"id":"hook","type":"webhook","url":"http://h.example.com/p?sig=QUERYSECRET"}]}`,
			[]string{`"hook"`, "https"}, []string{"QUERYSECRET", "h.example.com"}},
		{"malformed JSON", `{"channels":[{"id":"hook","type":"webhook","url":"https://h.example.com/JSONSECRET"`,
			[]string{"malformed JSON"}, []string{"JSONSECRET", "h.example.com"}},
		{"unknown field", `{"channels":[{"id":"hook","type":"webhook","url":"https://h.example.com/p","hmac_secrt":"TYPOSECRETVALUE"}]}`,
			[]string{"schema"}, []string{"TYPOSECRETVALUE", "hmac_secrt"}},
		{"wrong type", `{"channels":[{"id":"hook","type":"webhook","url":["https://h.example.com/ARRAYSECRET"]}]}`,
			[]string{"schema"}, []string{"ARRAYSECRET"}},
		{"trailing data", `{"channels":[{"id":"hook","type":"webhook","url":"https://h.example.com/p"}]} TRAILINGSECRET`,
			[]string{"trailing"}, []string{"TRAILINGSECRET"}},
		{"duplicate id", `{"channels":[{"id":"hook","type":"webhook","url":"https://a.example.com/p"},{"id":"hook","type":"webhook","url":"https://b.example.com/p"}]}`,
			[]string{`"hook"`, "twice"}, []string{"a.example.com", "b.example.com"}},
		{"bad id", `{"channels":[{"id":"Bad Id","type":"webhook","url":"https://h.example.com/p"}]}`,
			[]string{"#1", "id must match"}, []string{"Bad Id"}},
		{"no channels", `{"channels":[]}`, []string{"at least one channel"}, nil},
		{"console_url http", `{"console_url":"http://console.example.com","channels":[{"id":"hook","type":"webhook","url":"https://h.example.com/p"}]}`,
			[]string{"console_url"}, []string{"console.example.com"}},
		{"console_url userinfo", `{"console_url":"https://u:CONSOLEPASS@console.example.com","channels":[{"id":"hook","type":"webhook","url":"https://h.example.com/p"}]}`,
			[]string{"console_url"}, []string{"CONSOLEPASS", "console.example.com"}},
		{"console_url query", `{"console_url":"https://console.example.com/?t=CONSOLEQUERY","channels":[{"id":"hook","type":"webhook","url":"https://h.example.com/p"}]}`,
			[]string{"console_url"}, []string{"CONSOLEQUERY"}},
		{"console_url fragment", `{"console_url":"https://console.example.com/#CONSOLEFRAG","channels":[{"id":"hook","type":"webhook","url":"https://h.example.com/p"}]}`,
			[]string{"console_url"}, []string{"CONSOLEFRAG"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := Parse(c.raw)
			if err == nil {
				t.Fatalf("config accepted: %+v", cfg)
			}
			for _, want := range c.mustHave {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q lacks %q", err, want)
				}
			}
			for _, leak := range c.leaks {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("error %q leaks %q", err, leak)
				}
			}
		})
	}
}

// entraRaw is a one-channel config carrying an entra object.
func entraRaw(typ, extra, entraBody string) string {
	return `{"channels":[{"id":"c1","type":"` + typ + `","url":"https://hooks.example.com/trigger-value"` + extra + `,"entra":{` + entraBody + `}}]}`
}

const entraOK = `"tenant_id":"00000000-0000-4000-8000-000000000001","client_id":"00000000-0000-4000-8000-000000000002","client_secret":"secret-value-xyz"`

func TestParse_EntraRefusalsNameTheChannelAndFieldNeverAValue(t *testing.T) {
	smtp := `{"channels":[{"id":"c1","type":"smtp","host":"mail.example.com","port":587,"from":"a@example.com","to":["b@example.com"],"entra":{` + entraOK + `}}]}`
	cases := []struct{ name, raw, field string }{
		{"webhook", entraRaw("webhook", "", entraOK), "only for a teams channel"},
		{"slack", entraRaw("slack", "", entraOK), "only for a teams channel"},
		{"smtp", smtp, "only for a teams channel"},
		{"bearer", entraRaw("teams", `,"bearer_token":"bearer-value-xyz"`, entraOK), "bearer_token"},
		{"tenant", entraRaw("teams", "", `"tenant_id":"tenant-value-xyz","client_id":"00000000-0000-4000-8000-000000000002","client_secret":"secret-value-xyz"`), "tenant_id"},
		{"client", entraRaw("teams", "", `"tenant_id":"00000000-0000-4000-8000-000000000001","client_id":"client-value-xyz","client_secret":"secret-value-xyz"`), "client_id"},
		{"empty secret", entraRaw("teams", "", `"tenant_id":"00000000-0000-4000-8000-000000000001","client_id":"00000000-0000-4000-8000-000000000002","client_secret":""`), "client_secret"},
		{"control secret", entraRaw("teams", "", `"tenant_id":"00000000-0000-4000-8000-000000000001","client_id":"00000000-0000-4000-8000-000000000002","client_secret":"secret-value-xyz\n"`), "client_secret"},
		{"authority http", entraRaw("teams", "", entraOK+`,"authority":"http://login-value-xyz.example.com"`), "authority"},
		{"authority path", entraRaw("teams", "", entraOK+`,"authority":"https://login-value-xyz.example.com/path"`), "authority"},
		{"authority query", entraRaw("teams", "", entraOK+`,"authority":"https://login-value-xyz.example.com?x=1"`), "authority"},
		{"authority userinfo", entraRaw("teams", "", entraOK+`,"authority":"https://user-value-xyz:pw@login.example.com"`), "authority"},
		{"authority fragment", entraRaw("teams", "", entraOK+`,"authority":"https://login-value-xyz.example.com#f"`), "authority"},
		{"audience http", entraRaw("teams", "", entraOK+`,"audience":"http://aud-value-xyz.example.com/"`), "audience"},
		{"audience query", entraRaw("teams", "", entraOK+`,"audience":"https://aud-value-xyz.example.com/?x=1"`), "audience"},
		{"audience userinfo", entraRaw("teams", "", entraOK+`,"audience":"https://user-value-xyz@aud.example.com/"`), "audience"},
		{"audience fragment", entraRaw("teams", "", entraOK+`,"audience":"https://aud-value-xyz.example.com/#f"`), "audience"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(tc.raw)
			if err == nil {
				t.Fatal("accepted")
			}
			msg := err.Error()
			if !strings.Contains(msg, `channel "c1"`) || !strings.Contains(msg, tc.field) {
				t.Errorf("error %q does not name the channel and %q", msg, tc.field)
			}
			if strings.Contains(msg, "value-xyz") || strings.Contains(msg, "00000000-0000") {
				t.Errorf("error %q holds a value", msg)
			}
		})
	}
}

// An unknown key inside entra is the schema error, as for any other nested object.
func TestParse_EntraUnknownKeyRefusesBoot(t *testing.T) {
	_, err := Parse(entraRaw("teams", "", entraOK+`,"client_secrte":"typo-value-xyz"`))
	if err == nil || !strings.Contains(err.Error(), "does not match the schema") || strings.Contains(err.Error(), "value-xyz") {
		t.Fatalf("error = %v, want the schema error with no value", err)
	}
}

func TestParse_EntraAcceptsAndNormalises(t *testing.T) {
	c, err := Parse(entraRaw("teams", "", `"tenant_id":"00000000-0000-4000-8000-00000000ABCD","client_id":"00000000-0000-4000-8000-000000000002","client_secret":"s","authority":"https://login.microsoftonline.us/","audience":"https://api.flow.microsoft.us/"`))
	if err != nil {
		t.Fatal(err)
	}
	e := c.Channels[0].Entra
	if e.TenantID != "00000000-0000-4000-8000-00000000abcd" || e.Authority != "https://login.microsoftonline.us" || e.Audience != "https://api.flow.microsoft.us/" {
		t.Errorf("stored %+v", e)
	}
	if c.Channels[0].entra == nil || c.Channels[0].entra.scope != "https://api.flow.microsoft.us//.default" {
		t.Errorf("source = %+v", c.Channels[0].entra)
	}
	if d, err := Parse(entraRaw("teams", "", entraOK)); err != nil || d.Channels[0].entra.scope != "https://service.flow.microsoft.com//.default" || d.Channels[0].entra.authority.String() != "https://login.microsoftonline.com" {
		t.Errorf("defaults: %v %+v", err, d)
	}
	if plain, err := Parse(`{"channels":[{"id":"c1","type":"teams","url":"https://hooks.example.com/x"}]}`); err != nil || plain.Channels[0].entra != nil {
		t.Errorf("a channel without entra built a source: %v", err)
	}
}

// An authority is kept as parsed, so a scoped address is stored usable or refused with a field-only error.
func TestParse_EntraAuthorityIsAlwaysUsableOrRefused(t *testing.T) {
	for _, authority := range []string{
		"https://login.microsoftonline.com/", "https://login.microsoftonline.com", "https://localhost:8443/",
		"https://[fe80::1%25eth0]", "https://[fe80::1%25eth0]:8443/", "https://[2001:db8::1]/", "https://[fe80::1%eth0]/", "https://[fe80::1%]",
		"https://[fe80::1%25]", "https://[fe80::1", "https://:443", "https://%zz.example.com",
	} {
		c, err := Parse(entraRaw("teams", "", entraOK+`,"authority":`+strconv.Quote(authority)))
		if err != nil {
			if !strings.Contains(err.Error(), `channel "c1"`) || !strings.Contains(err.Error(), "authority") || strings.Contains(err.Error(), "fe80") {
				t.Errorf("%q: error %q is not field-only", authority, err)
			}
			continue
		}
		u := c.Channels[0].entra.authority
		if u == nil || u.Scheme != "https" || u.Hostname() == "" || u.Path != "" {
			t.Errorf("%q: stored authority %v is not usable", authority, u)
			continue
		}
		if got := u.JoinPath("tenant", "oauth2", "v2.0", "token").String(); !strings.HasPrefix(got, u.String()+"/tenant/") {
			t.Errorf("%q: token URL %q", authority, got)
		}
		if _, err := Parse(entraRaw("teams", "", entraOK+`,"authority":`+strconv.Quote(c.Channels[0].Entra.Authority))); err != nil {
			t.Errorf("%q: the stored form %q does not parse again: %v", authority, c.Channels[0].Entra.Authority, err)
		}
	}
}
