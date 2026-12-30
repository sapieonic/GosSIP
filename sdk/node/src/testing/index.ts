// Test doubles for applications that use the SDK. Not for production.
export { FakeEdge, type FakeEdgeOptions, type FakeRequest, type Fault, newId } from './fake-edge.js';
export { FakeMedia } from './media.js';
export { type SignedRequest, signRequest, type SignRequestInput } from './signed-request.js';
