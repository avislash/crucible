import { afterEach, describe, expect, it, vi } from 'vitest';
import { createHubClient } from './client';
import type { HubSocket } from './hub/streamHub';
import { MockHub } from './mock/mockHub';

class FakeSocket implements HubSocket {
  constructor(readonly url: string) {
    // The URL is captured for completeness; these tests never open a socket.
  }

  close(): void {
    // No-op: nothing is connected.
  }

  addEventListener(): void {
    // No-op: nothing is connected.
  }

  removeEventListener(): void {
    // No-op: nothing is connected.
  }
}

describe('createHubClient', () => {
  afterEach(() => {
    vi.unstubAllEnvs();
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  it('defaults to the mock hub when VITE_CRUCIBLE_HUB is unset', () => {
    vi.useFakeTimers();

    const client = createHubClient();

    expect(client).toBeInstanceOf(MockHub);
    expect(client.name).toBe('mock');
    client.close();
  });

  it('uses the mock hub for "mock"', () => {
    vi.useFakeTimers();
    vi.stubEnv('VITE_CRUCIBLE_HUB', 'mock');

    const client = createHubClient();

    expect(client).toBeInstanceOf(MockHub);
    expect(client.name).toBe('mock');
    client.close();
  });

  it('uses the stream hub for "hub"', () => {
    vi.stubEnv('VITE_CRUCIBLE_HUB', 'hub');
    vi.stubGlobal('WebSocket', FakeSocket);

    const client = createHubClient();

    expect(client.name).toBe('hub');
    client.close();
  });

  it('rejects any other value with a clear error', () => {
    vi.stubEnv('VITE_CRUCIBLE_HUB', 'other');

    expect(() => createHubClient()).toThrow(/supported values are "mock" and "hub"/);
  });
});
