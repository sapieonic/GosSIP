import { GossipClient, TrunkSync } from '@magick-comms/gossip-sdk';

const gossip = new GossipClient({
  baseUrl: 'http://gossip.internal.example:8080',
  token: process.env['GOSSIP_TOKEN'] ?? '',
});

// Keeps the edge's trunks and numbers equal to what this function returns.
const sync = new TrunkSync({
  client: gossip,
  consumer: 'voice-core', // your consumer id at the edge
  source: async () => ({
    trunks: [
      {
        id: 'main',
        config: {
          host: 'sip.example.com',
          transport: 'udp',
          auth: { mode: 'digest', username: 'user', password: process.env['TRUNK_PASSWORD'] ?? '' },
          number_format: 'e164_plus',
          caller_id_header: 'from',
          max_channels: 10,
          cps: 2,
        },
      },
    ],
    dids: [{ number: '+918055500001', config: { trunk_id: 'main' } }],
  }),
});
sync.start();
await sync.requestSync();

const attempt = 'attempt-0001'; // your own id for this attempt to call
const { call } = await gossip.calls.create(
  {
    to: '+918055500002',
    from: '+918055500001',
    trunk_id: 'main',
    stream_url: 'wss://voice.example.com/media',
    client_ref: attempt,
  },
  { idempotencyKey: attempt },
);
console.log(call.id, call.state);
