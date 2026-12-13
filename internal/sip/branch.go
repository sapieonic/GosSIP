package sip

import (
	"context"
	"fmt"

	"github.com/emiago/sipgo"
	siplib "github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"

	"github.com/sapieonic/gossip/internal/core"
)

// Do sends req over t in a new client transaction and returns its final response. sipgo
// builds the missing headers as it does by default, but the top Via's branch comes from
// core.NewSIPBranch, because sipgo draws its branches from math/rand (red team RT-02,
// ADR 0042).
func (s *Stack) Do(ctx context.Context, t Transport, req *siplib.Request) (*siplib.Response, error) {
	c := s.Client(t)
	if c == nil {
		return nil, fmt.Errorf("sip: no client for transport %q", t)
	}
	return c.Do(ctx, req, withRandomBranch)
}

// withRandomBranch is the sipgo client option of Do: sipgo builds the missing headers,
// then the top Via's branch is replaced by one from core.NewSIPBranch.
func withRandomBranch(c *sipgo.Client, req *siplib.Request) error {
	if err := sipgo.ClientRequestBuild(c, req); err != nil {
		return err
	}
	if v := req.Via(); v != nil {
		v.Params.Add("branch", core.NewSIPBranch())
	}
	return nil
}

// DoDigest answers the 401 or 407 challenge res to req, sent with Do over t, with digest
// credentials and sends req again in a new transaction, with CSeq + 1 and a fresh Via, as
// sipgo's DoDigestAuth does, but with a branch from crypto/rand. It returns the final
// response.
func (s *Stack) DoDigest(ctx context.Context, t Transport, req *siplib.Request, res *siplib.Response, username, password string) (*siplib.Response, error) {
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
	return s.Do(ctx, t, req)
}
