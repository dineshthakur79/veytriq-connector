/**
 * What the connector's part that reads files needs, and nothing else (spec 34.5: the door is published, its files part
 * included). It reaches the drivers, the file readers, the job methods and the policy's fingerprint, never the
 * compiler, the read path, the vault or the database of Veytriq's own: the files part imports only this.
 */
export { openDriver, type Driver } from "./driver";
export { pgDriver } from "./postgres";
export type { Engine } from "./plan-types";
export { AGENT_METHODS, type AgentJob } from "./methods";
export { policyHash, type ConnectorPolicy } from "./policy-hash";
export { wallClock } from "./dates";
export * as files from "./files";
export { readCompanyFile, type FileKind, type FileNote, type KeptNames } from "./files";
