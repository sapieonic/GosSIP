package core

import "crypto/rand"

// SIPBranchCookie is RFC 3261's magic cookie (§8.1.1.7): every branch the edge issues starts
// with it.
const SIPBranchCookie = "z9hG4bK"

// NewSIPTag returns a new From or To tag: 26 characters of base32 from crypto/rand (130
// bits). The known-dialog bucket (ADR 0042) trusts a request that carries the edge's own
// tag, so the tag must be unguessable; sipgo's GenerateTagN uses math/rand (red team RT-02).
func NewSIPTag() string { return rand.Text() }

// NewSIPBranch returns a new Via branch: the RFC 3261 magic cookie, a dot (as sipgo writes
// it) and 26 characters of base32 from crypto/rand. A response is matched to its client
// transaction by the branch, so a guessable one would let a spoofer answer our requests.
func NewSIPBranch() string { return SIPBranchCookie + "." + rand.Text() }
