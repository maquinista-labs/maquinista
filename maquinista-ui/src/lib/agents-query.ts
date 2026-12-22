import type { AgentListFilters } from "@/lib/types";

// Default agents view (ADR-0029 / OS-4): the last seven days of anything
// that is not a cleanly stopped/archived session. Terminated sessions stay
// reachable by selecting a state filter or searching — either interaction
// drops the default window so the search covers the whole fleet.
export const DEFAULT_AGENT_STATE = "running,idle,failed,frozen";
export const DEFAULT_AGENT_SINCE = "7d";
export const AGENT_PAGE_SIZE = 50;
export const AGENT_RENDER_CAP = 600;

// Explicit "all" is a real filter value, not the empty default view: it
// sends every state the gateway knows (archived included) and no time window.
export const ALL_AGENT_STATE =
  "running,idle,failed,frozen,stopped,archived";

export const AGENT_STATE_FILTERS = [
  { value: "running", label: "Running" },
  { value: "idle", label: "Idle" },
  { value: "failed", label: "Failed" },
  { value: "frozen", label: "Frozen" },
  { value: "stopped", label: "Stopped" },
  { value: "archived", label: "Archived" },
  { value: ALL_AGENT_STATE, label: "All" },
] as const;

export const AGENT_ROLE_FILTERS = [
  { value: "implementer", label: "Implementer" },
  { value: "reviewer", label: "Reviewer" },
  { value: "fixer", label: "Fixer" },
  { value: "merger", label: "Merger" },
  { value: "other", label: "Other" },
] as const;

export const DEFAULT_AGENT_FILTERS: AgentListFilters = {
  state: "",
  role: "",
  q: "",
};

export function normalizeAgentFilters(
  filters: AgentListFilters,
): AgentListFilters {
  return {
    state: filters.state?.trim() ?? "",
    role: filters.role?.trim() ?? "",
    q: filters.q?.trim() ?? "",
  };
}

export function isDefaultAgentView(filters: AgentListFilters): boolean {
  const f = normalizeAgentFilters(filters);
  return f.state === "" && f.role === "" && f.q === "";
}

// buildAgentsPath is shared by the Server Component (SSR page 1) and the
// client hook so both speak exactly the same gateway query.
export function buildAgentsPath(
  filters: AgentListFilters,
  cursor?: string | null,
  limit = AGENT_PAGE_SIZE,
): string {
  const f = normalizeAgentFilters(filters);
  const params = new URLSearchParams();
  params.set("limit", String(limit));
  if (f.state) params.set("state", f.state);
  else if (f.q) params.set("state", ALL_AGENT_STATE);
  if (f.role) params.set("role", f.role);
  if (f.q) params.set("q", f.q);
  if (isDefaultAgentView(f)) {
    params.set("state", DEFAULT_AGENT_STATE);
    params.set("seen_since", DEFAULT_AGENT_SINCE);
  }
  if (cursor) params.set("cursor", cursor);
  return `/api/agents?${params.toString()}`;
}

export function agentFiltersKey(filters: AgentListFilters): string {
  const f = normalizeAgentFilters(filters);
  return `${f.state}\u0000${f.role}\u0000${f.q}`;
}
