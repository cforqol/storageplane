// SPDX-License-Identifier: AGPL-3.0-or-later

// Package policy decides what an authenticated client CN may do on a remote.
//
// A remote's policy is its list of grants {cn, prefix, mode}. Evaluation is
// default deny: a CN with no grant covering a path gets nothing. Grants cover
// reads as well as writes. Among a CN's grants the longest prefix that contains
// the path decides, so a narrow "ro" grant can fence off part of a wider "rw"
// one. Prefixes and paths are compared segment by segment and byte for byte;
// both must already be canonical (see router.ValidatePath). The read_only
// ceiling of a remote is enforced by the router before the policy is asked.
package policy
