import type { components as Frames } from './generated/media-frames.js';
import type { components } from './generated/openapi.js';

// Readable names for the generated types. Nothing about the wire format is written by hand here.
type Schemas = components['schemas'];

export type Call = Schemas['Call'];
export type CallCreateRequest = Schemas['CallCreateRequest'];
export type CallRecording = Schemas['CallRecording'];
export type Trunk = Schemas['Trunk'];
/** Body of `PUT /v1/trunks/{id}`: always the whole trunk, with its password. */
export type TrunkConfig = Schemas['TrunkPutRequest'];
export type TrunkCheckResult = Schemas['TrunkCheckResult'];
export type TrunkHealth = Schemas['TrunkHealth'];
export type Did = Schemas['Did'];
/** Body of `PUT /v1/dids/{number}`. */
export type DidConfig = Schemas['DidPutRequest'];
export type Health = Schemas['Health'];
export type CallStatus = Schemas['CallStatus'];
export type CallReason = Schemas['CallReason'];
export type ErrorCode = Schemas['ErrorCode'];

export type RingingCallback = Schemas['callback-ringing'];
export type AnswerCallback = Schemas['callback-answer'];
export type HangupCallback = Schemas['callback-hangup'];
export type RecordingCallback = Schemas['callback-recording'];
export type InboundOfferCallback = Schemas['callback-inbound-offer'];
export type InboundStatusCallback = Schemas['callback-inbound-status'];
export type EdgeStartedCallback = Schemas['callback-edge-started'];

/** Every callback of the contract, told apart by `event`. */
export type GossipCallback =
  | RingingCallback
  | AnswerCallback
  | HangupCallback
  | RecordingCallback
  | InboundOfferCallback
  | InboundStatusCallback
  | EdgeStartedCallback;

/** The consumer's answer to an inbound offer. */
export type InboundOfferStream = Schemas['stream'];
export type InboundOfferReject = Schemas['reject'];
export type InboundOfferAnswer = InboundOfferStream | InboundOfferReject;

/** Media WebSocket frames, as in api/schemas/ws-*.json. */
export type MediaFrames = Frames['schemas'];
