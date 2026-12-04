/** What a connector may be asked to do, and one piece of work as it collects it. */
export const AGENT_METHODS = ["ping", "readStructure", "inspectLogin", "runPlan", "scopeLeftBehind", "probe", "readSelf", "listParts", "proposePolicy"] as const;
export type AgentMethod = (typeof AGENT_METHODS)[number];

export interface AgentJob {
  id: string;
  method: AgentMethod;
  args: unknown;
}
