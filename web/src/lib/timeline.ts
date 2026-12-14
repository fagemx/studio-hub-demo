import type { ProjectShot } from './types';

// Match the server's video cursor: auxiliary tracks never extend the base,
// and take source length is independent of the requested shot duration.
export function projectTimelineDurationMs(shots: ProjectShot[]): number {
  let end = 0;
  const ordered = [...shots].sort((a, b) => a.sort_order - b.sort_order || a.created_at.localeCompare(b.created_at) || a.id.localeCompare(b.id));
  for (const shot of ordered) {
    if (shot.track !== 'video') continue;
    const offset = shot.params.start_ms;
    const start = typeof offset === 'number' && Number.isInteger(offset) && offset >= 0 && offset <= 600_000 ? offset : end;
    end = Math.max(end, start + shot.duration_ms);
  }
  return end;
}
