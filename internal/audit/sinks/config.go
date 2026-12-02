// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Config is the top-level JSON configuration block for the sinks subsystem.
// Example:
//
//	{
//	  "syslog":  {"network": "udp", "addr": "localhost:514"},
//	  "webhook": {"url": "https://siem.example.com/ingest", "bearer_token": "...", "batch_size": 50},
//	  "file":    {"path": "/var/log/wardyn/audit.log", "max_bytes": 52428800, "keep": 3},
//	  "otlp":    {"endpoint": "https://otel.example.com:4318", "bearer_token": "...", "batch_size": 100},
//	  "otlp_metrics": {"endpoint": "https://otel.example.com:4318", "interval": "60s"}
//	}
//
// Omitting a top-level key disables that sink entirely.
type Config struct {
	// RedactKey is the site key the sinks' hash rules use (see RedactConfig).
	RedactKey *RedactKey     `json:"redact_key,omitempty"`
	Syslog    *SyslogConfig  `json:"syslog,omitempty"`
	Webhook   *WebhookConfig `json:"webhook,omitempty"`
	File      *FileConfig    `json:"file,omitempty"`
	OTLP      *OTLPConfig    `json:"otlp,omitempty"`
	// OTLPMetrics is not an audit sink: it pushes the /metrics series (OTLPMetrics)
	// and sends no audit row, so metrics can go to a collector without the logs.
	OTLPMetrics *OTLPMetricsConfig `json:"otlp_metrics,omitempty"`
}

// Source (WARDYN_AUDIT_SOURCE), when set, is stamped as an extra "source"
// field on every event a sink serializes, so one SIEM index can tell apart
// ingests from several wardynd instances. Set once at boot; never mutated.
var Source string

// marshalEvent serializes ev like json.Marshal, merging in Source as a
// "source" field when set; every sink calls this instead of json.Marshal directly.
func marshalEvent(ev types.AuditEvent) ([]byte, error) {
	if Source == "" {
		return json.Marshal(ev)
	}
	return json.Marshal(struct {
		types.AuditEvent
		Source string `json:"source"`
	}{ev, Source})
}

// SyslogConfig is the JSON-serialisable counterpart of SyslogSink fields.
type SyslogConfig struct {
	// Network is the transport: "tcp", "udp", or "" for local socket.
	Network string `json:"network,omitempty"`
	// Addr is the remote endpoint, e.g. "host:514". Empty = local socket.
	Addr string `json:"addr,omitempty"`
	// Redact drops or hashes named fields of what this sink exports; nil exports every field.
	Redact   *RedactConfig `json:"redact,omitempty"`
	redactor *redactor
}

// redactError is a refused redact_key or redact block; sink is "" for the key.
type redactError struct {
	sink string
	err  error
}

func (e *redactError) Error() string {
	if e.sink == "" {
		return e.err.Error()
	}
	return e.sink + ": " + e.err.Error()
}

func (e *redactError) Unwrap() error { return e.err }

// configErr wraps a decodeConfig error for the caller named fn: a refused redact block reads as that sink's
// own error, anything else as bad JSON.
func configErr(fn string, err error) error {
	if re := (*redactError)(nil); errors.As(err, &re) {
		return fmt.Errorf("%s: %w", fn, err)
	}
	return fmt.Errorf("%s: invalid JSON: %w", fn, err)
}

// sinkRedactors names each configured audit sink's redactor, nil for a block with no redact rules.
func (c *Config) sinkRedactors() map[string]*redactor {
	out := map[string]*redactor{}
	if c.Syslog != nil {
		out["syslog"] = c.Syslog.redactor
	}
	if c.Webhook != nil {
		out["webhook"] = c.Webhook.redactor
	}
	if c.File != nil {
		out["file"] = c.File.redactor
	}
	if c.OTLP != nil {
		out["otlp"] = c.OTLP.redactor
	}
	return out
}

// resolveRedact validates redact_key and every sink's redact block, and fills each sink's redactor.
func (c *Config) resolveRedact() (err error) {
	if k := c.RedactKey; k != nil {
		if !redactKeyID.MatchString(k.ID) {
			return &redactError{err: errors.New("redact_key: id must be 1 to 32 characters of A-Z, a-z, 0-9, '.', '_' or '-'")}
		}
		if len(k.Secret) < redactMinSecret {
			return &redactError{err: errors.New("redact_key: secret must be at least 32 bytes")}
		}
	}
	if c.Syslog != nil {
		c.Syslog.redactor, err = c.build("syslog", c.Syslog.Redact)
	}
	if err == nil && c.Webhook != nil {
		c.Webhook.redactor, err = c.build("webhook", c.Webhook.Redact)
	}
	if err == nil && c.File != nil {
		c.File.redactor, err = c.build("file", c.File.Redact)
	}
	if err == nil && c.OTLP != nil {
		c.OTLP.redactor, err = c.build("otlp", c.OTLP.Redact)
	}
	return err
}

// build resolves one sink's redact block; nil for a sink with none.
func (c *Config) build(sink string, rc *RedactConfig) (*redactor, error) {
	if rc == nil {
		return nil, nil
	}
	r, err := newRedactor(*rc, c.RedactKey)
	if err != nil {
		return nil, &redactError{sink: sink, err: err}
	}
	return r, nil
}

// decodeConfig refuses a key no sink block knows, and anything after the object:
// a typo such as "syslg" would otherwise parse to no sink and boot with forwarding off.
// It also resolves every redact block, so ParseSinks and AcknowledgedWebhook refuse a bad one at boot.
func decodeConfig(cfgJSON []byte) (Config, error) {
	var cfg Config
	dec := json.NewDecoder(bytes.NewReader(cfgJSON))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, err
	}
	if dec.More() {
		return Config{}, errors.New("unexpected data after the config object")
	}
	if err := cfg.resolveRedact(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// ParseSinks parses cfgJSON into the enabled sinks, for wrapping in a Fanout;
// the caller must Close() any Closer sinks (SyslogSink, FileSink) on
// shutdown, including any sinks returned alongside an error.
func ParseSinks(cfgJSON []byte) ([]audit.Sink, error) {
	cfg, err := decodeConfig(cfgJSON)
	if err != nil {
		return nil, configErr("sinks.ParseSinks", err)
	}
	var out []audit.Sink

	if cfg.Syslog != nil {
		s, err := NewSyslogSink(cfg.Syslog.Network, cfg.Syslog.Addr)
		if err != nil {
			return out, fmt.Errorf("sinks.ParseSinks: syslog: %w", err)
		}
		s.redactor = cfg.Syslog.redactor
		out = append(out, s)
	}

	if cfg.Webhook != nil {
		if cfg.Webhook.Delivery == DeliveryAcknowledged {
			// Acknowledged delivery is not a fan-out sink: the leader-only loop
			// reads the stored trail from the durable checkpoint instead
			// (AckedWebhook). The config is still validated exactly as the
			// sink would have, so a bad one refuses boot here rather than at
			// first delivery.
			c := cfg.Webhook.withDefaults()
			if _, _, _, err := c.validate(); err != nil {
				return out, fmt.Errorf("sinks.ParseSinks: webhook: %w", err)
			}
		} else {
			s, err := NewWebhookSink(*cfg.Webhook)
			if err != nil {
				return out, fmt.Errorf("sinks.ParseSinks: webhook: %w", err)
			}
			out = append(out, s)
		}
	}

	if cfg.File != nil {
		s, err := NewFileSink(*cfg.File)
		if err != nil {
			return out, fmt.Errorf("sinks.ParseSinks: file: %w", err)
		}
		out = append(out, s)
	}

	if cfg.OTLP != nil {
		s, err := NewOTLPSink(*cfg.OTLP)
		if err != nil {
			return out, fmt.Errorf("sinks.ParseSinks: otlp: %w", err)
		}
		out = append(out, s)
	}

	if cfg.OTLPMetrics != nil {
		// Not a fan-out sink; NewOTLPMetrics builds the push. Checked here so a bad
		// block refuses boot rather than leaving the push off.
		if _, err := cfg.OTLPMetrics.settings(); err != nil {
			return out, fmt.Errorf("sinks.ParseSinks: otlp_metrics: %w", err)
		}
	}

	return out, nil
}

// AcknowledgedWebhook returns the defaulted webhook config when the sinks
// config asks for acknowledged delivery, and nil otherwise — so a caller that
// would start the leader-only loop asks one question instead of re-parsing the
// JSON. An empty or blank cfgJSON (no sinks configured at all) is nil, nil.
// A config that fails validation is an error, exactly as ParseSinks reports
// it: boot has already refused it by the time this runs.
func AcknowledgedWebhook(cfgJSON []byte) (*WebhookConfig, error) {
	if len(bytes.TrimSpace(cfgJSON)) == 0 {
		return nil, nil
	}
	cfg, err := decodeConfig(cfgJSON)
	if err != nil {
		return nil, configErr("sinks.AcknowledgedWebhook", err)
	}
	if cfg.Webhook == nil || cfg.Webhook.Delivery != DeliveryAcknowledged {
		return nil, nil
	}
	c := cfg.Webhook.withDefaults()
	if _, _, _, err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}
