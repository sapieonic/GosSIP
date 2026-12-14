package limits

import (
	"errors"

	"github.com/sapieonic/gossip/internal/core"
)

// Limit names the limit that refused a call; the values are the contract's
// error.details.limit strings.
type Limit string

// Limits reported in errors.
const (
	LimitConsumerChannels Limit = "consumer_channels"
	LimitConsumerCPS      Limit = "consumer_cps"
	LimitTrunkChannels    Limit = "trunk_channels"
	LimitTrunkCPS         Limit = "trunk_cps"
	LimitGlobalChannels   Limit = "global_channels"
	// LimitRTPPorts and LimitSystemResources are not counters of this package: the
	// session manager reports them when the RTP port pool is empty or the process is out
	// of file descriptors or socket buffers (EMFILE, ENFILE, ENOBUFS).
	LimitRTPPorts        Limit = "rtp_ports"
	LimitSystemResources Limit = "system_resources"
	// Inbound admission (ADR 0038). They refuse inbound INVITEs only (SIP 503 with
	// Retry-After), never an API request.
	LimitInboundTrunkCPS            Limit = "inbound_trunk_cps"
	LimitInboundUnconfirmedTrunk    Limit = "inbound_unconfirmed_trunk"
	LimitInboundUnconfirmedConsumer Limit = "inbound_unconfirmed_consumer"
)

// QuotaError means the consumer's own channel maximum or CPS budget is
// exhausted (error code quota_exceeded).
type QuotaError struct{ Limit Limit }

func (e *QuotaError) Error() string { return "quota exceeded: " + string(e.Limit) }

// Code returns core.ErrQuotaExceeded.
func (e *QuotaError) Code() core.ErrorCode { return core.ErrQuotaExceeded }

// CapacityError means a trunk ceiling, trunk CPS or the shared global pool is
// exhausted (error code capacity_exceeded).
type CapacityError struct{ Limit Limit }

func (e *CapacityError) Error() string { return "capacity exceeded: " + string(e.Limit) }

// Code returns core.ErrCapacityExceeded.
func (e *CapacityError) Code() core.ErrorCode { return core.ErrCapacityExceeded }

var (
	// ErrUnknownConsumer is returned for a consumer that is not configured.
	ErrUnknownConsumer = errors.New("limits: unknown consumer")
	// ErrTrunkNotOwned is returned when the trunk key names another consumer.
	ErrTrunkNotOwned = errors.New("limits: trunk belongs to another consumer")
)
