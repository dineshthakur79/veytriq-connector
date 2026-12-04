import { createHash } from "node:crypto";

/**
 * The policy a connector holds on the customer's machine and enforces by itself (spec 34.5, RES-022): the companies it
 * reads for, the approved lists and their details, the details whose values never leave, and a local row cap. It is
 * worked out here from the approved read maps and sent to the connector; the connector applies a narrower one at once
 * and holds any wider one until a person approves it on the connector's own page. Its fields match the connector's
 * (policy.go, files/src/agent/policy.ts).
 */
export interface ConnectorPolicy {
  version: 1;
  scopes: { level: string; setting: string | null; scopeValue: string }[];
  lists: Record<string, { details: string[]; shared?: boolean }>;
  withheld?: string[];
  rowCap?: number;
  /** The customer's own services the door lets out (34.5): a new one waits for a person on that computer. */
  destinations?: ConnectorDestination[];
}

export interface ConnectorDestination {
  name: string;
  host: string;
  port: number;
}

/** The same fingerprint the connector works out: the policy as JSON, in the connector's own field order. */
export function policyHash(policy: ConnectorPolicy): string {
  const ordered = {
    version: policy.version,
    scopes: policy.scopes.map((s) => ({ level: s.level, setting: s.setting, scopeValue: s.scopeValue })),
    lists: Object.fromEntries(
      Object.keys(policy.lists)
        .sort()
        .map((key) => [key, { details: policy.lists[key]!.details, ...(policy.lists[key]!.shared ? { shared: true } : {}) }]),
    ),
    ...(policy.withheld?.length ? { withheld: policy.withheld } : {}),
    ...(policy.rowCap ? { rowCap: policy.rowCap } : {}),
    ...(policy.destinations?.length ? { destinations: policy.destinations.map((d) => ({ name: d.name, host: d.host, port: d.port })) } : {}),
  };
  return createHash("sha256").update(JSON.stringify(ordered)).digest("hex");
}
