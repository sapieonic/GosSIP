package sip

import (
	"errors"
	"fmt"

	siplib "github.com/emiago/sipgo/sip"
)

// ErrParserPanic is returned by ParseMessage when sipgo's parser panicked.
// The fuzz test FuzzSIPMessage fails on it, so a sipgo upgrade that
// introduces a panic is caught before it reaches a transport goroutine,
// where it would crash the process.
var ErrParserPanic = errors.New("sip: parser panic")

// ParseMessage parses one SIP message with sipgo's default parser. It never
// panics: a panic inside sipgo becomes ErrParserPanic.
func ParseMessage(b []byte) (msg siplib.Message, err error) {
	defer func() {
		if r := recover(); r != nil {
			msg, err = nil, fmt.Errorf("%w: %v", ErrParserPanic, r)
		}
	}()
	return siplib.ParseMessage(b)
}
