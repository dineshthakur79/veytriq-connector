/** Stable API error codes (spec Appendix B). The HTTP layer renders these as RFC 9457 problem+json. */
export const errorCatalogue = {
  bad_request: { status: 400, title: "Bad request" },
  unauthenticated: { status: 401, title: "Missing or invalid credentials" },
  tenant_unresolved: { status: 401, title: "Token does not map to a tenant" },
  permission_denied: { status: 403, title: "Permission denied" },
  not_found: { status: 404, title: "Not found" },
  conflict: { status: 409, title: "Conflict" },
  revision_conflict: { status: 409, title: "Stale revision" },
  instance_locked: { status: 409, title: "Instance is locked" },
  ai_not_certified: { status: 409, title: "Model is below the certification threshold" },
  validation_failed: { status: 422, title: "Validation failed" },
  vqx_type_error: { status: 422, title: "Expression type error" },
  graph_invalid: { status: 422, title: "Procedure graph is invalid" },
  approver_set_empty: { status: 422, title: "An approval stage can resolve to nobody" },
  binding_conflict: { status: 422, title: "Conflicting requirement bindings" },
  automation_cycle: { status: 422, title: "Automation cycle detected" },
  quota_exceeded: { status: 429, title: "Edition quota reached" },
  rate_limited: { status: 429, title: "Too many requests" },
  ai_budget_exhausted: { status: 429, title: "AI credit cap reached" },
  ai_disabled: { status: 403, title: "AI capability is off or not permitted" },
  ai_provider_failed: { status: 502, title: "The AI provider failed" },
  read_denied: { status: 403, title: "This read is not allowed" },
  licence_lapsed: { status: 403, title: "The licence has lapsed" },
  connection_unhealthy: { status: 503, title: "Live connection failed" },
  internal_error: { status: 500, title: "Internal error" },
} as const;

export type ErrorCode = keyof typeof errorCatalogue;

/** One problem inside a document or request, addressed by RFC 6901 JSON pointer. */
export interface Issue {
  pointer: string;
  code: string;
  message: string;
}

/** An error that is safe to return to API callers. */
export class VeytriqError extends Error {
  readonly status: number;

  constructor(
    readonly code: ErrorCode,
    message?: string,
    readonly issues: Issue[] = [],
  ) {
    super(message ?? errorCatalogue[code].title);
    this.name = "VeytriqError";
    this.status = errorCatalogue[code].status;
  }
}
