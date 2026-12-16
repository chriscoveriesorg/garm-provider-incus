// SPDX-License-Identifier: Apache-2.0
package provider

import (
	"strings"
	"testing"
)

// Three real stopped clones reused a numeric volume ID. Instance and logical
// volume identifiers are individually pseudonymized with SHA-256, truncated
// and formatted as their original types. All were inactive before release.
var observedLeaves = []string{
	"2ba2368e-14c9-4f7a-b3da-824393f8fc53.3b9f83-223c-80a1-41c1-1942-40b8-32dbb8.0",
	"48820153-1508-494c-a45b-9076dcf27c2c.65ce1b-71ff-76d7-0db4-33b6-d804-ac32e9.0",
	"da856e17-2111-4061-894b-ff5382c1a8e1.675661-6e25-3859-a215-7dd4-c188-77a64c.0",
}

func TestRetirementIdentity(t *testing.T) {
	for i, leaf := range observedLeaves {
		id := strings.Split(leaf, ".")[0]
		for j, candidate := range observedLeaves {
			if matchesVolume(candidate, id) != (i == j) {
				t.Fatal("cross-generation acceptance")
			}
		}
		for _, bad := range []string{"", id, leaf[:len(leaf)-1], leaf + "\n"} {
			if matchesVolume(bad, id) {
				t.Fatal("accepted incomplete identity")
			}
		}
	}
}
