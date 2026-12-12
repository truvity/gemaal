// Copyright 2026 Truvity B.V.. All rights reserved.
// SPDX-License-Identifier: MIT

package lane

import (
	"fmt"
	"regexp"
)

// maxDomainLen bounds an installs domain, well inside the 253 a DNS name
// may have once a lane label is put in front of it.
const maxDomainLen = 200

// domainShape is a DNS name of at least two labels: dot-separated
// RFC 1123 labels, lowercase.
var domainShape = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)+$`)

// ValidateInstallsDomain asserts the domain a lane's host sits under: a
// plain lowercase DNS name with at least two labels, so no scheme, port,
// path or wildcard. A lane's host is Name + "." + domain.
func ValidateInstallsDomain(domain string) error {
	if len(domain) > maxDomainLen || !domainShape.MatchString(domain) {
		return fmt.Errorf("installs domain %q is not a plain lowercase DNS name (no scheme, port, path or wildcard)", domain)
	}

	return nil
}
