package sip

import (
	"context"
	"fmt"

	"github.com/emiago/sipgo"
	siplib "github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"

	"github.com/sapieonic/gossip/internal/core"
)

// WithRandomBranch is a sipgo client option for Client.Do: sipgo builds the missing headers
// as it does by default, then the top Via's branch is replaced by one from
// core.NewSIPBranch, because sipgo draws its branches from math/rand (red team RT-02,
// ADR 0042). Pass it on every Do of a request that has no Via of its own.
func WithRandomBranch(c *sipgo.Client, req *siplib.Request) error {
	if err := sipgo.ClientRequestBuild(c, req); err != nil {
		return err
	}
	if v := req.Via(); v != nil {
		v.Params.Add("branch", core.NewSIPBranch())
	}
	return nil
}

// DoDigest answers the 401 or 407 challenge res to req with digest credentials and sends
// req again in a new transaction, with CSeq + 1 and a fresh Via, as sipgo's DoDigestAuth
// does, but with a branch from crypto/rand (WithRandomBranch). It returns the final
// response.
func DoDigest(ctx context.Context, c *sipgo.Client, req *siplib.Request, res *siplib.Response, username, password string) (*siplib.Response, error) {
	chal, err := Challenge(res)
	if err != nil {
		return nil, err
	}
	chal.Algorithm = siplib.ASCIIToUpper(chal.Algorithm) // as sipgo: tolerate lower case
	cred, err := digest.Digest(chal, digest.Options{
		Method:   req.Method.String(),
		URI:      req.Recipient.Addr(),
		Username: username,
		Password: password,
	})
	if err != nil {
		return nil, fmt.Errorf("sip: digest: %w", err)
	}
	name := "Authorization"
	if res.StatusCode == 407 {
		name = "Proxy-Authorization"
	}
	req.RemoveHeader(name)
	req.AppendHeader(siplib.NewHeader(name, cred.String()))
	if cseq := req.CSeq(); cseq != nil {
		cseq.SeqNo++
	}
	req.RemoveHeader("Via")
	return c.Do(ctx, req, WithRandomBranch)
}
