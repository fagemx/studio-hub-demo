import { useEffect, useRef, useState } from 'react';
import type { RealtimeEvent } from '../lib/types';
import { ApiError, api } from '../lib/api';

export type SseStatus = 'disconnected' | 'connecting' | 'connected' | 'reconnecting';

const WORKSPACE_EVENT_NAMES = [
  'order.preview_queued',
  'job.claimed',
  'job.progress',
  'order.preview_ready',
  'order.paid_queued',
  'order.completed',
  'job.failed',
  'project.take_queued',
  'project.take_ready',
  'project.compose_queued',
  'project.compose_ready',
  'project.job_progress',
  'project.job_failed',
] as const;

export interface UseStudioEventsOptions {
  enabled: boolean;
  sessionKey?: string;
  onEvent?: (ev: RealtimeEvent) => void;
  onSessionInvalid?: () => void;
}

export interface StudioEventsState {
  status: SseStatus;
  events: RealtimeEvent[];
  lastPingAt: string | null;
  clearEvents: () => void;
}

export function useStudioEvents({ enabled, sessionKey, onEvent, onSessionInvalid }: UseStudioEventsOptions): StudioEventsState {
  const [status, setStatus] = useState<SseStatus>(enabled ? 'connecting' : 'disconnected');
  const [events, setEvents] = useState<RealtimeEvent[]>([]);
  const [lastPingAt, setLastPingAt] = useState<string | null>(null);

  const onEventRef = useRef(onEvent);
  onEventRef.current = onEvent;
  const onInvalidRef = useRef(onSessionInvalid);
  onInvalidRef.current = onSessionInvalid;

  useEffect(() => {
    setEvents([]);
    setLastPingAt(null);
    if (!enabled) {
      setStatus('disconnected');
      return;
    }

    if (typeof EventSource === 'undefined') {
      setStatus('disconnected');
      return;
    }

    let cancelled = false;
    let source: EventSource | null = null;
    let reconnectTimer: ReturnType<typeof setTimeout> | null = null;
    const probeController = new AbortController();
    let probePending = false;
    let lastProbe = -Infinity;
    const invalidateSession = () => {
      if (cancelled) return;
      cancelled = true;
      source?.close();
      if (reconnectTimer) clearTimeout(reconnectTimer);
      probeController.abort();
      setStatus('disconnected');
      setEvents([]);
      setLastPingAt(null);
      onInvalidRef.current?.();
    };

    const connect = () => {
      if (cancelled) return;
      setStatus((prev) => (prev === 'connected' ? 'connected' : 'connecting'));

      const es = new EventSource('/api/v1/events/stream', { withCredentials: true });
      source = es;
      let closed = false;

      const handleOpen = () => {
        if (!cancelled && !closed) setStatus('connected');
      };

      const handleConnected = () => {
        if (!cancelled && !closed) setStatus('connected');
      };

      const handlePing = () => {
        if (!cancelled && !closed) {
          setStatus('connected');
          setLastPingAt(new Date().toISOString());
        }
      };

      const handleReconnect = () => {
        if (cancelled || closed) return;
        closed = true;
        setStatus('reconnecting');
        es.close();
        if (reconnectTimer) clearTimeout(reconnectTimer);
        reconnectTimer = setTimeout(connect, 1200);
      };

      const handleError = () => {
        if (cancelled || closed) return;
        setStatus('reconnecting');
        if (!probePending && Date.now() - lastProbe >= 5000) {
          probePending = true;
          lastProbe = Date.now();
          void api.getMe(probeController.signal).catch((err: unknown) => {
            if (!cancelled && err instanceof ApiError && err.isUnauthorized) invalidateSession();
          }).finally(() => { probePending = false; });
        }
        // CONNECTING retains native retries; CLOSED needs a new EventSource.
        if (es.readyState === EventSource.CLOSED) handleReconnect();
      };

      const handleWorkspaceEvent = (rawEv: Event) => {
        if (cancelled || closed) return;
        const msg = rawEv as MessageEvent<string>;
        if (!msg.data) return;
        try {
          const parsed = JSON.parse(msg.data) as RealtimeEvent;
          if (!parsed.type) {
            parsed.type = rawEv.type;
          }
          setEvents((prev) => [parsed, ...prev].slice(0, 40));
          onEventRef.current?.(parsed);
        } catch {
          // Ignore malformed event payload
        }
      };

      es.addEventListener('open', handleOpen);
      es.addEventListener('connected', handleConnected);
      es.addEventListener('ping', handlePing);
      es.addEventListener('reconnect', handleReconnect);
      es.addEventListener('error', handleError);
      const handleSessionInvalid = () => {
        if (cancelled || closed) return;
        closed = true;
        invalidateSession();
      };
      es.addEventListener('session_revoked', handleSessionInvalid);
      es.addEventListener('session_expired', handleSessionInvalid);
      for (const name of WORKSPACE_EVENT_NAMES) {
        es.addEventListener(name, handleWorkspaceEvent);
      }
    };

    connect();

    return () => {
      cancelled = true;
      probeController.abort();
      if (reconnectTimer) {
        clearTimeout(reconnectTimer);
      }
      if (source) {
        source.close();
      }
      setStatus('disconnected');
    };
  }, [enabled, sessionKey]);

  return {
    status,
    events,
    lastPingAt,
    clearEvents: () => setEvents([]),
  };
}
