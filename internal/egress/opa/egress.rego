# Wardyn egress host and method verdicts.
#
# The engine hands this module the run's allow and deny lists already split by
# internal/egress/domainmatch (the one reading of a list entry), as data.spec,
# and one request as input. Hosts reach it lower-cased with the trailing dot
# trimmed and any IP literal in canonical form. It decides the host verdict and
# whether the method passes, and nothing else: the port rule, host rules, the
# private-IP guard and first-use approval stay in the proxy.
package wardyn.egress

# The bundle's version. Bump it with any change to this file; the engine adds a
# digest of the file's bytes, so an unbumped edit is still told apart.
bundle_version := "wardyn-egress/1"

denies(h) if h in data.spec.denied_exact

denies(h) if concat(":", [h, format_int(input.port, 10)]) in data.spec.denied_exact_port

denies(h) if {
	some w in data.spec.denied_wild
	endswith(h, w)
}

denies(h) if {
	some w in data.spec.denied_wild_port
	w.port == input.port
	endswith(h, w.suffix)
}

# alt_host is the address a non-standard literal spelling names; it is read for
# denies only, never for an allow.
denied if denies(input.host)

denied if {
	input.alt_host != ""
	denies(input.alt_host)
}

allowed if input.host in data.spec.allowed_exact

allowed if concat(":", [input.host, format_int(input.port, 10)]) in data.spec.allowed_exact_port

allowed if {
	some w in data.spec.allowed_wild
	endswith(input.host, w)
}

allowed if {
	some w in data.spec.allowed_wild_port
	w.port == input.port
	endswith(input.host, w.suffix)
}

verdict := "deny" if {
	denied
} else := "allow" if {
	allowed
} else := "allow" if {
	data.spec.allow_all
} else := "unknown"

default method_allowed := false

method_allowed if count(data.spec.allowed_methods) == 0

method_allowed if upper(input.method) in data.spec.allowed_methods
