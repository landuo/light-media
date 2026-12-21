export const LIVE_LOG_LIMIT = 2000;
export type LiveLogEntry = Record<string, any>;

// Live log frames arrive oldest first while the page shows newest first. Merge
// a whole SSE burst with one pass so the list is copied and rendered once.
// Existing entries keep their order; duplicate ids (including duplicates inside
// the same burst) are dropped and the retained count keeps the existing cap.
export function appendLiveLogs(
  existing: LiveLogEntry[],
  incoming: LiveLogEntry[],
  limit = LIVE_LOG_LIMIT,
): LiveLogEntry[] {
  if (!incoming.length) return existing;
  const seen = new Set<unknown>();
  for (const entry of existing) if (entry?.id) seen.add(entry.id);
  const accepted: LiveLogEntry[] = [];
  for (const entry of incoming) {
    if (entry?.id) {
      if (seen.has(entry.id)) continue;
      seen.add(entry.id);
    }
    accepted.push(entry);
  }
  if (!accepted.length) return existing;
  return [...accepted.reverse(), ...existing].slice(0, limit);
}
