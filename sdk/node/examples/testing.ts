import { GossipClient, TrunkSync, type TrunkSource } from '@magick-comms/gossip-sdk';
import { FakeEdge } from '@magick-comms/gossip-sdk/testing';

/** The edge restarts and its message is lost; the next call finds out. */
export async function survivesARestart(loadTrunks: TrunkSource): Promise<string[]> {
  const edge = new FakeEdge();
  const gossip = new GossipClient({ baseUrl: 'http://edge.example.com', token: edge.token, fetch: edge.fetch });
  const sync = new TrunkSync({ client: gossip, consumer: edge.consumer, source: loadTrunks });
  sync.start();
  await sync.requestSync();

  edge.restart(); // forgets everything, as the real one
  await gossip.health(); // any request shows the new boot id
  await sync.requestSync();
  await sync.stop();
  return edge.trunkIds;
}
