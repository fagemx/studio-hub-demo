import { useCallback, useReducer, useRef, type SetStateAction } from 'react';
import type { ProjectDetail, ProjectDoc, ProjectShot } from '../lib/types';

export interface ShotDraft {
  title: string;
  prompt: string;
  narration: string;
  duration_ms: number;
  provider: string;
  character_item_id: string;
  voice_item_id: string;
}

export function shotDraft(shot: ProjectShot): ShotDraft {
  return { title: shot.title, prompt: shot.prompt, narration: shot.narration, duration_ms: shot.duration_ms,
    provider: shot.provider, character_item_id: shot.character_item_id ?? '', voice_item_id: shot.voice_item_id ?? '' };
}

interface DraftState {
  docs: Record<string, string>;
  shots: Record<string, ShotDraft>;
  docBases: Record<string, { content: string; version: string }>;
  shotBases: Record<string, string>;
  dirtyDocs: Set<string>;
  dirtyShots: Set<string>;
  conflicts: Set<string>;
  server?: ProjectDetail;
}

function empty(): DraftState {
  return { docs: {}, shots: {}, docBases: {}, shotBases: {}, dirtyDocs: new Set(), dirtyShots: new Set(), conflicts: new Set() };
}
const version = (doc: ProjectDoc) => `${doc.id}:${doc.rev_no}`;

export function useProjectDrafts(projectId: string | null) {
  const states = useRef(new Map<string, DraftState>());
  const current = useRef(projectId);
  current.current = projectId;
  const [, render] = useReducer((n: number) => n + 1, 0);
  const stateFor = useCallback((id: string) => {
    let state = states.current.get(id);
    if (!state) { state = empty(); states.current.set(id, state); }
    return state;
  }, []);
  const notify = useCallback((id: string) => { if (current.current === id) render(); }, []);

  const mergeServer = useCallback((id: string, server: ProjectDetail) => {
    const state = stateFor(id);
    state.server = server;
    for (const doc of server.docs) {
      if (state.dirtyDocs.has(doc.doc_kind) && state.docs[doc.doc_kind] === doc.content_md) {
        state.dirtyDocs.delete(doc.doc_kind);
        state.conflicts.delete(`doc:${doc.doc_kind}`);
      }
      if (state.dirtyDocs.has(doc.doc_kind)) {
        if (state.docBases[doc.doc_kind]?.version !== version(doc)) state.conflicts.add(`doc:${doc.doc_kind}`);
      } else {
        state.docs[doc.doc_kind] = doc.content_md;
        state.docBases[doc.doc_kind] = { content: doc.content_md, version: version(doc) };
      }
    }
    for (const shot of server.shots) {
      const incoming = shotDraft(shot);
      if (state.dirtyShots.has(shot.id) && JSON.stringify(state.shots[shot.id]) === JSON.stringify(incoming)) {
        state.dirtyShots.delete(shot.id);
        state.conflicts.delete(`shot:${shot.id}`);
      }
      if (state.dirtyShots.has(shot.id)) {
        if (state.shotBases[shot.id] !== JSON.stringify(incoming)) state.conflicts.add(`shot:${shot.id}`);
      } else {
        state.shots[shot.id] = incoming;
        state.shotBases[shot.id] = JSON.stringify(incoming);
      }
    }
    for (const kind of state.dirtyDocs) {
      if (state.docBases[kind]?.version && !server.docs.some((d) => d.doc_kind === kind)) state.conflicts.add(`doc:${kind}`);
    }
    for (const id of state.dirtyShots) {
      if (!server.shots.some((s) => s.id === id)) state.conflicts.add(`shot:${id}`);
    }
    notify(id);
  }, [stateFor, notify]);

  const setDocDrafts = useCallback((action: SetStateAction<Record<string, string>>) => {
    const id = current.current;
    if (!id) return;
    const state = stateFor(id);
    state.docs = typeof action === 'function' ? action(state.docs) : action;
    for (const [kind, value] of Object.entries(state.docs)) {
      if (value !== (state.docBases[kind]?.content ?? '')) state.dirtyDocs.add(kind);
      else { state.dirtyDocs.delete(kind); state.conflicts.delete(`doc:${kind}`); }
    }
    notify(id);
  }, [stateFor, notify]);

  const setShotDrafts = useCallback((action: SetStateAction<Record<string, ShotDraft>>) => {
    const id = current.current;
    if (!id) return;
    const state = stateFor(id);
    state.shots = typeof action === 'function' ? action(state.shots) : action;
    for (const [shotId, value] of Object.entries(state.shots)) {
      if (JSON.stringify(value) !== state.shotBases[shotId]) state.dirtyShots.add(shotId);
      else { state.dirtyShots.delete(shotId); state.conflicts.delete(`shot:${shotId}`); }
    }
    notify(id);
  }, [stateFor, notify]);

  const savedDoc = useCallback((id: string, kind: string, submitted: string, saved: ProjectDoc) => {
    const state = stateFor(id);
    if (state.docs[kind] === submitted) state.docs[kind] = saved.content_md;
    state.docBases[kind] = { content: saved.content_md, version: version(saved) };
    if (state.docs[kind] === saved.content_md) state.dirtyDocs.delete(kind);
    else state.dirtyDocs.add(kind);
    state.conflicts.delete(`doc:${kind}`);
    notify(id);
  }, [stateFor, notify]);

  const savedShot = useCallback((id: string, shotId: string, submitted: ShotDraft, saved: ProjectShot) => {
    const state = stateFor(id);
    const incoming = shotDraft(saved);
    if (JSON.stringify(state.shots[shotId]) === JSON.stringify(submitted)) state.shots[shotId] = incoming;
    state.shotBases[shotId] = JSON.stringify(incoming);
    if (JSON.stringify(state.shots[shotId]) === state.shotBases[shotId]) state.dirtyShots.delete(shotId);
    else state.dirtyShots.add(shotId);
    state.conflicts.delete(`shot:${shotId}`);
    notify(id);
  }, [stateFor, notify]);

  const reloadConflicts = useCallback((id: string) => {
    const state = stateFor(id);
    for (const key of state.conflicts) {
      const [kind, ...rest] = key.split(':');
      const item = rest.join(':');
      if (kind === 'doc') {
        state.dirtyDocs.delete(item);
        delete state.docs[item];
        delete state.docBases[item];
      } else {
        state.dirtyShots.delete(item);
        delete state.shots[item];
        delete state.shotBases[item];
      }
    }
    state.conflicts.clear();
    if (state.server) mergeServer(id, state.server);
  }, [stateFor, mergeServer]);

  const state = projectId ? stateFor(projectId) : empty();
  return { docDrafts: state.docs, shotDrafts: state.shots, conflicts: [...state.conflicts],
    setDocDrafts, setShotDrafts, mergeServer, savedDoc, savedShot, reloadConflicts,
    getDoc: (id: string, kind: string) => stateFor(id).docs[kind] ?? '',
    getShot: (id: string, shotId: string) => stateFor(id).shots[shotId] };
}
