// One call through an edge and a simulated trunk on this machine. See "Try it locally" in the README.
import { createServer } from 'node:http';
import { WebSocketServer } from 'ws';
import { GossipClient, MEDIA_SUBPROTOCOL, MediaCallRegistry, MemoryNonceStore, parseCallback, TrunkSync, verifyRequest } from '@magick-comms/gossip-sdk';

const { GOSSIP_URL = 'http://127.0.0.1:8080', TRUNK_PORT = '5070', PORT = '3000' } = process.env;
const { GOSSIP_CONSUMER = 'local', GOSSIP_TOKEN = 'local-control-token-0123456789abcdefgh', GOSSIP_SECRET = 'local-callback-secret-0123456789abcdef' } = process.env;
const checks = { consumer: GOSSIP_CONSUMER, secrets: [GOSSIP_SECRET], nonceStore: new MemoryNonceStore() };

const gossip = new GossipClient({ baseUrl: GOSSIP_URL, token: GOSSIP_TOKEN });
const media = new MediaCallRegistry({});
/** @type {(callId: string) => void} */
let finished = () => {};

const server = createServer(async (req, res) => {
  try {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const rawBody = Buffer.concat(chunks);
    const verified = await verifyRequest({ method: 'POST', url: `http://127.0.0.1:${PORT}${req.url}`, headers: req.headers, rawBody, ...checks });
    if (!verified.ok) return void res.writeHead(verified.httpStatus).end();
    const event = parseCallback(rawBody);
    if (event.event === 'edge-started') return void res.writeHead(sync.handleCallback(event) ? 204 : 503).end();
    console.log('callback:', event.event, event.event === 'hangup' ? `${event.status}, talked for ${event.duration_s} s` : '');
    res.writeHead(204).end();
    if (event.event === 'hangup') finished(event.call_id);
  } catch {
    res.writeHead(503).end();
  }
});

const sockets = new WebSocketServer({ noServer: true, handleProtocols: () => MEDIA_SUBPROTOCOL });
server.on('upgrade', async (req, socket, head) => {
  socket.on('error', () => socket.destroy());
  const verified = await verifyRequest({ method: 'GET', url: `ws://127.0.0.1:${PORT}${req.url}`, headers: req.headers, ...checks });
  if (!verified.ok) return void socket.destroy();
  sockets.handleUpgrade(req, socket, head, (ws) => media.accept(ws));
});

media.on('call', (call) => {
  let frames = 0;
  call.on('audio', ({ audio }) => {
    call.sendAudio(audio); // the trunk sends it back, so this goes round until the call ends
    if (++frames === 100) void gossip.calls.hangup(call.callId);
  });
  call.on('ended', () => console.log('media:', frames, 'frames of 20 ms'));
});

const sync = new TrunkSync({
  client: gossip,
  consumer: GOSSIP_CONSUMER,
  source: async () => ({
    trunks: [
      {
        id: 'simulated',
        config: {
          host: '127.0.0.2',
          port: Number(TRUNK_PORT),
          transport: 'udp',
          auth: { mode: 'ip' },
          number_format: 'e164_plus',
          caller_id_header: 'from',
          max_channels: 2,
          cps: 1,
        },
      },
    ],
  }),
  onError: (error, { phase }) => console.error('sync:', phase, error instanceof Error ? error.message : error),
});

await new Promise((resolve) => void server.listen(Number(PORT), '127.0.0.1', () => resolve(undefined)));
sync.start();
const { outcome, pushed } = await sync.requestSync();
console.log('sync:', outcome, pushed, 'pushed');

const ended = new Promise((resolve) => (finished = resolve));
const { call } = await gossip.calls.create(
  { to: '+919990000001', from: '+918055500001', trunk_id: 'simulated', stream_url: `ws://127.0.0.1:${PORT}/media` },
  { idempotencyKey: `local-${Date.now()}` },
);
console.log('call:', call.id);
await ended;
await sync.stop();
media.close();
server.close();
