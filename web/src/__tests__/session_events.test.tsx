import { act, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { api, ApiError } from '../lib/api';
import type { MeResult } from '../lib/types';
import { useStudioEvents } from '../hooks/useStudioEvents';

class TestEventSource {
  static CLOSED = 2;
  static CONNECTING = 0;
  static OPEN = 1;
  static instances: TestEventSource[] = [];
  listeners = new Map<string, Array<(e: Event) => void>>();
  closed = false;
  readyState = TestEventSource.OPEN;
  constructor() { TestEventSource.instances.push(this); }
  addEventListener(type: string, cb: (e: Event) => void) { this.listeners.set(type, [...(this.listeners.get(type) ?? []), cb]); }
  emit(type: string, data: unknown = {}) { this.listeners.get(type)?.forEach((cb) => cb(new MessageEvent(type, { data: JSON.stringify(data) }))); }
  close() { this.closed = true; this.readyState = TestEventSource.CLOSED; }
}

describe('Session SSE lifecycle', () => {
  beforeEach(() => { vi.useFakeTimers(); TestEventSource.instances = []; vi.stubGlobal('EventSource', TestEventSource); });
  afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks(); });

  it('bounds events at 40 and clears old session events, connections and reconnect timers', () => {
    const { result, rerender, unmount } = renderHook(({ key }) => useStudioEvents({ enabled: true, sessionKey: key }), { initialProps: { key: 'a' } });
    const old = TestEventSource.instances[0];
    act(() => { for (let i = 0; i < 60; i++) old.emit('project.take_ready', { type: 'project.take_ready', message: String(i) }); });
    expect(result.current.events).toHaveLength(40);
    act(() => old.emit('reconnect'));
    rerender({ key: 'b' });
    expect(old.closed).toBe(true);
    expect(result.current.events).toHaveLength(0);
    act(() => { old.emit('project.take_ready', { type: 'project.take_ready' }); vi.advanceTimersByTime(2000); });
    expect(TestEventSource.instances).toHaveLength(2);
    expect(result.current.events).toHaveLength(0);
    const latest = TestEventSource.instances[1];
    act(() => latest.emit('reconnect'));
    unmount();
    act(() => vi.advanceTimersByTime(2000));
    expect(latest.closed).toBe(true);
    expect(TestEventSource.instances).toHaveLength(2);
  });

  it.each(['session_revoked', 'session_expired'])('terminates %s once and cannot reconnect', (name) => {
    const invalid = vi.fn();
    const { result } = renderHook(() => useStudioEvents({ enabled: true, onSessionInvalid: invalid }));
    const source = TestEventSource.instances[0];
    act(() => { source.emit('project.take_ready', { type: 'project.take_ready' }); source.emit(name); source.emit(name); source.emit('reconnect'); vi.advanceTimersByTime(10000); });
    expect(invalid).toHaveBeenCalledTimes(1);
    expect(source.closed).toBe(true);
    expect(result.current.status).toBe('disconnected');
    expect(result.current.events).toHaveLength(0);
    expect(TestEventSource.instances).toHaveLength(1);
  });

  it('probes only once per error burst, preserves transient failures, and ends only on 401', async () => {
    let reject!: (e: unknown) => void;
    const probe = vi.spyOn(api, 'getMe').mockImplementationOnce(() => new Promise((_r, fail) => { reject = fail; }));
    const invalid = vi.fn();
    const { result } = renderHook(() => useStudioEvents({ enabled: true, onSessionInvalid: invalid }));
    const source = TestEventSource.instances[0];
    act(() => { for (let i = 0; i < 30; i++) source.emit('error'); source.emit('ping'); });
    expect(probe).toHaveBeenCalledTimes(1);
    await act(async () => { reject(new ApiError(503, 'unavailable', 'unavailable')); });
    act(() => source.emit('error'));
    expect(probe).toHaveBeenCalledTimes(1);
    expect(invalid).not.toHaveBeenCalled();
    expect(source.closed).toBe(false);
    probe.mockRejectedValueOnce(new ApiError(401, 'unauthorized', 'unauthorized'));
    await act(async () => { vi.advanceTimersByTime(5001); source.emit('error'); });
    expect(probe).toHaveBeenCalledTimes(2);
    expect(invalid).toHaveBeenCalledTimes(1);
    expect(result.current.status).toBe('disconnected');
    expect(source.closed).toBe(true);
  });

  it.each(['success', 'unavailable'])('recreates a CLOSED source after a %s auth probe without logging out', async (response) => {
    const probe = vi.spyOn(api, 'getMe');
    if (response === 'success') probe.mockResolvedValue({} as MeResult);
    else probe.mockRejectedValue(new ApiError(503, 'unavailable', 'unavailable'));
    const invalid = vi.fn();
    const { result } = renderHook(() => useStudioEvents({ enabled: true, onSessionInvalid: invalid }));
    const old = TestEventSource.instances[0];
    old.readyState = TestEventSource.CLOSED;
    await act(async () => { for (let i = 0; i < 30; i++) old.emit('error'); });
    expect(probe).toHaveBeenCalledTimes(1);
    expect(vi.getTimerCount()).toBe(1);
    act(() => vi.advanceTimersByTime(1200));
    expect(TestEventSource.instances).toHaveLength(2);
    expect(old.closed).toBe(true);
    act(() => TestEventSource.instances[1].emit('connected'));
    expect(result.current.status).toBe('connected');
    expect(invalid).not.toHaveBeenCalled();
  });

  it('preserves native CONNECTING retries and cancels a CLOSED retry on 401', async () => {
    let fail!: (e: unknown) => void;
    const probe = vi.spyOn(api, 'getMe').mockImplementation(() => new Promise((_r, reject) => { fail = reject; }));
    const invalid = vi.fn();
    renderHook(() => useStudioEvents({ enabled: true, onSessionInvalid: invalid }));
    const source = TestEventSource.instances[0];
    source.readyState = TestEventSource.CONNECTING;
    act(() => source.emit('error'));
    expect(vi.getTimerCount()).toBe(0);
    expect(source.closed).toBe(false);
    source.readyState = TestEventSource.CLOSED;
    act(() => { for (let i = 0; i < 30; i++) source.emit('error'); });
    expect(probe).toHaveBeenCalledTimes(1);
    expect(vi.getTimerCount()).toBe(1);
    await act(async () => fail(new ApiError(401, 'unauthorized', 'unauthorized')));
    act(() => vi.advanceTimersByTime(5000));
    expect(invalid).toHaveBeenCalledTimes(1);
    expect(TestEventSource.instances).toHaveLength(1);
  });
});
