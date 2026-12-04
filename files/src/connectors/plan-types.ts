/** What a compiled read is, apart from the compiler (plan.ts), so the drivers need only this. */
export interface Output {
  name: string;
  kind: "value" | "dimension" | "aggregate";
  /** The column was not fetched: the caller may not see it. */
  masked: boolean;
}

export interface ReadPlan {
  entity: string;
  text: string;
  /** Parameter values. The tenant scope is not among them: the data plane fills it in. */
  params: unknown[];
  /** 1-based position of the tenant-scope parameter, or null for a read of shared reference data only. */
  scopeParam: number | null;
  /**
   * 1-based position of the company's time zone, where the statement itself must name it (SQL Server, which has
   * no zone of the session); filled in by the driver from the scope, like the tenant value. Absent elsewhere.
   */
  zoneParam?: number | null;
  outputs: Output[];
  aggregate: boolean;
  grouped: boolean;
  /** Whether small groups are withheld. Only code that never shows its result to anyone is exempt. */
  suppress: boolean;
  minGroupSize: number;
  rowCap: number;
  timeoutMs: number;
  /** For the read log: names only. */
  tables: string[];
  columns: string[];
  /**
   * Lists of this read that were held to the asker's own branch or their own entries, by the list's key on the
   * read map. A figure over such a list is that person's figure, and what shows it must say so. Absent where
   * nothing was narrowed.
   */
  narrowed?: { entity: string; by: ("branch" | "own")[] }[];
}

export type Engine = "postgresql" | "sqlserver" | "mysql";
