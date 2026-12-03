export type BypassEntry = { path: string; added: string };
/** `error` is set when the file exists but cannot be read. */
export type BypassRead = { entries: BypassEntry[]; error?: string };

/** ${XDG_STATE_HOME:-~/.local/state}/context-guru/bypass.json */
export function bypassPath(env?: NodeJS.ProcessEnv): string;
/** A missing file gives { entries: [] }. */
export function readBypass(file: string): BypassRead;
/** A read error gives { bypassed: true, unreadable: true }: the list fails closed. */
export function bypassedBy(folder: string, read: BypassRead): { bypassed: boolean; by?: string; unreadable?: true };
/** Throws when the list is unreadable or stays locked for 2 s. */
export function addBypass(file: string, folder: string, now: Date): { result: "added" | "already" | "covered"; by?: string };
export function removeBypass(file: string, folder: string): { result: "removed" | "not-listed" | "covered-by-parent"; by?: string };
