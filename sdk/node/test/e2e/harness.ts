import { type ChildProcess, spawn } from 'node:child_process';
import { mkdirSync, mkdtempSync, rmSync } from 'node:fs';
import { type AddressInfo, createServer } from 'node:net';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { inject, vi } from 'vitest';
import type { TrunkConfig } from '../../src/index.js';

export const TOKEN = 'gtk_sdk_test_token_0123456789abcdefghijklmnop';
export const SECRET = 'gsk_sdk_test_secret_0123456789abcdefghijklmnop';
export const CONSUMER = 'agency';
export const FROM = '+918045671234';

/** The simulated trunk's numbering plan (test/simtrunk/plan). */
export const PLAN = {
  echo: '+919990000001',
  busy: '+919990000002',
  farEndBye: '+919990000007',
  tone: '+919990000008',
  dtmf: '+919990000010',
};

export async function freePort(): Promise<number> {
  const server = createServer().listen(0, '127.0.0.1');
  await new Promise((resolve) => server.once('listening', resolve));
  const { port } = server.address() as AddressInfo;
  await new Promise((resolve) => server.close(resolve));
  return port;
}

export function until<T>(what: () => T, timeout = 15_000): Promise<NonNullable<T>> {
  return vi.waitFor(
    () => {
      const value = what();
      if (!value) throw new Error(`not yet: ${what.toString()}`);
      return value;
    },
    { timeout, interval: 20 },
  );
}

async function end(child: ChildProcess | undefined, signal: NodeJS.Signals): Promise<void> {
  if (!child || child.exitCode !== null || child.signalCode !== null) return;
  const exited = new Promise((resolve) => child.once('exit', resolve));
  child.kill(signal);
  await exited;
}

/** The simulated trunk as a process. */
export class SimTrunk {
  private constructor(
    private readonly child: ChildProcess,
    readonly port: number,
    readonly hook: string,
  ) {}

  /** @param target SIP address of the edge, for inbound calls. */
  static async start(target: string): Promise<SimTrunk> {
    const args = ['-ip', '127.0.0.2', '-port', '0', '-hook', '127.0.0.1:0', '-target', target];
    const child = spawn(join(inject('bin'), 'gossip-simtrunk'), args, { stdio: ['ignore', 'pipe', 'ignore'] });
    const line = await new Promise<string>((resolve, reject) => {
      createInterface({ input: child.stdout }).once('line', resolve);
      child.once('exit', (code) => reject(new Error(`the simulated trunk exited with ${code}`)));
    });
    const { udp, hook } = JSON.parse(line) as { udp: string; hook: string };
    return new SimTrunk(child, Number(udp.split(':')[1]), hook);
  }

  config(overrides: Partial<TrunkConfig> = {}): TrunkConfig {
    return {
      host: '127.0.0.2',
      port: this.port,
      transport: 'udp',
      auth: { mode: 'ip' },
      number_format: 'e164_plus',
      caller_id_header: 'from',
      max_channels: 5,
      cps: 20,
      options: { enabled: false },
      ...overrides,
    };
  }

  /** Calls `to` through the edge. */
  async dial(to: string): Promise<void> {
    const body = JSON.stringify({ to, bye_after_s: 1 });
    const response = await fetch(`${this.hook}/dial`, { method: 'POST', headers: { 'content-type': 'application/json' }, body });
    if (!response.ok) throw new Error(`dial: ${response.status} ${await response.text()}`);
  }

  stop(): Promise<void> {
    return end(this.child, 'SIGKILL');
  }
}

/** One edge that can be killed and started again on the same addresses and spool. */
export class RealEdge {
  readonly log: string[] = [];
  readonly #work = mkdtempSync(join(tmpdir(), 'gossip-sdk-e2e-'));
  #child: ChildProcess | undefined;

  private constructor(
    readonly control: string,
    readonly ops: string,
    readonly sip: string,
    private readonly rtpPorts: string,
    private readonly env: Record<string, string>,
  ) {
    for (const dir of ['spool', 'clips']) mkdirSync(join(this.#work, dir));
  }

  /** Chooses addresses without starting. `consumer` is the `host:port` of the test's own server. */
  static async prepare(consumer: string, rtpPorts: string, env: Record<string, string> = {}): Promise<RealEdge> {
    const [control, ops, sip] = [await freePort(), await freePort(), await freePort()];
    const local = {
      GOSSIP_CONSUMER_AGENCY_CALLBACK_URL: `http://${consumer}/events`,
      GOSSIP_CONSUMER_AGENCY_INBOUND_OFFER_URL: `http://${consumer}/offers`,
      GOSSIP_CONSUMER_AGENCY_ALLOWED_URL_PREFIXES: `http://${consumer}/,ws://${consumer}/`,
    };
    return new RealEdge(`http://127.0.0.1:${control}`, `http://127.0.0.1:${ops}`, `127.0.0.1:${sip}`, rtpPorts, { ...local, ...env });
  }

  async start(): Promise<void> {
    const work = this.#work;
    const sipPort = this.sip.split(':')[1]!;
    const child = spawn(join(inject('bin'), 'gossip'), [], {
      stdio: ['ignore', 'pipe', 'pipe'],
      env: {
        PATH: process.env['PATH'],
        HOME: work,
        GOSSIP_EXTERNAL_IP: '127.0.0.1',
        GOSSIP_BIND_IP: '127.0.0.1',
        GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP: 'true',
        GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS: 'true',
        GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS: 'true',
        GOSSIP_ALLOW_INSECURE_URLS: 'true',
        GOSSIP_SIP_UDP_PORT: sipPort,
        GOSSIP_SIP_TCP_PORT: sipPort,
        // Below the ephemeral range, and apart from the ranges the Go suites use.
        GOSSIP_RTP_PORTS: this.rtpPorts,
        GOSSIP_CONTROL_ADDR: this.control.slice('http://'.length),
        GOSSIP_OPS_ADDR: this.ops.slice('http://'.length),
        GOSSIP_ADMIN_TOKEN: 'gat_sdk_test_admin_token_0123456789abcdefghij',
        GOSSIP_GLOBAL_CHANNELS: '10',
        GOSSIP_DRAIN_DEADLINE: '1s',
        GOSSIP_SPOOL_DIR: join(work, 'spool'),
        GOSSIP_CLIPS_DIR: join(work, 'clips'),
        GOSSIP_CONSUMERS: CONSUMER,
        GOSSIP_CONSUMER_AGENCY_TOKENS: TOKEN,
        GOSSIP_CONSUMER_AGENCY_CALLBACK_SECRETS: SECRET,
        GOSSIP_CONSUMER_AGENCY_RESERVED_CHANNELS: '1',
        GOSSIP_CONSUMER_AGENCY_MAX_CHANNELS: '5',
        GOSSIP_CONSUMER_AGENCY_CPS: '20',
        ...this.env,
      },
    });
    this.#child = child;
    let ready = false;
    for (const stream of [child.stdout, child.stderr]) {
      createInterface({ input: stream }).on('line', (text) => {
        this.log.push(text);
        ready ||= text.includes('"msg":"ready"');
      });
    }
    await until(() => {
      if (child.exitCode !== null) throw new Error(`the edge exited:\n${this.log.slice(-20).join('\n')}`);
      return ready;
    }, 30_000);
  }

  /** SIGKILL: no hangup, no BYE, nothing written. */
  crash(): Promise<void> {
    return end(this.#child, 'SIGKILL');
  }

  async dispose(): Promise<void> {
    await this.crash();
    rmSync(this.#work, { recursive: true, force: true });
  }

  /** The sum of a counter's series whose labels contain `labels`. */
  async metric(name: string, labels = ''): Promise<number> {
    const text = await (await fetch(`${this.ops}/metrics`)).text();
    return text
      .split('\n')
      .filter((line) => line.startsWith(`${name}{`) && line.includes(labels))
      .reduce((sum, line) => sum + Number(line.slice(line.lastIndexOf(' ') + 1)), 0);
  }
}
