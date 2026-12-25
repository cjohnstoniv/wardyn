// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package yamlstrict holds the YAML reading rules the CLI's file readers and the server's template import share,
// so a document is not stored with a value other than the one written.
package yamlstrict

import (
	"fmt"
	"regexp"

	yaml "gopkg.in/yaml.v3"
)

var (
	otherBaseInt = regexp.MustCompile(`^[-+]?0[0-9_xXoObB]`)
	// core12Int is YAML 1.2's own hexadecimal and octal, which yaml.v3 and the console read alike.
	core12Int = regexp.MustCompile(`^0(x[0-9a-fA-F]+|o[0-7]+)$`)
)

// CheckInt refuses n when it is an integer written with a leading zero, or with a base prefix YAML 1.2 does not
// have: yaml.v3 reads 0600 as 384, while a YAML 1.2 reader, the console's among them, reads 600.
func CheckInt(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode && n.ShortTag() == "!!int" && otherBaseInt.MatchString(n.Value) && !core12Int.MatchString(n.Value) {
		return fmt.Errorf("the number %q is ambiguous between YAML versions: write it in decimal", n.Value)
	}
	return nil
}

// CheckInts is CheckInt on n and every node under it.
func CheckInts(n *yaml.Node) error {
	if err := CheckInt(n); err != nil {
		return err
	}
	for _, c := range n.Content {
		if err := CheckInts(c); err != nil {
			return err
		}
	}
	return nil
}

// DatesAsText retags every scalar YAML resolves as a timestamp as a string, so it decodes as the text it was
// written as, not as a time encoded again as RFC 3339.
func DatesAsText(n *yaml.Node) {
	if n.Kind == yaml.ScalarNode && n.ShortTag() == "!!timestamp" {
		n.Tag = "!!str"
	}
	for _, c := range n.Content {
		DatesAsText(c)
	}
}
