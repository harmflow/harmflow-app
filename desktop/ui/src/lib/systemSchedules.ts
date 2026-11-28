// The system schedules screen's reading of what the daemon serves: each trigger as written and in plain language, and
// the search and filters of the list. The daemon reads the system; the interface only shows what it served.
import type { SystemSchedule, SystemScheduleTrigger } from "../api/types";
import i18n from "../i18n";
import { describeCron } from "./schedule";

type Calendar = NonNullable<SystemScheduleTrigger["calendar"]>;

/** The keys of a calendar interval in the order launchd's documentation lists them, with launchd's own names. */
const CALENDAR_KEYS: Array<[keyof Calendar, string]> = [
  ["minute", "Minute"],
  ["hour", "Hour"],
  ["day", "Day"],
  ["weekday", "Weekday"],
  ["month", "Month"],
];

/**
 * The cron expression of a calendar interval, which launchd reads as cron does: a missing key is a wildcard, Weekday 7
 * is Sunday, and a day fires when either Day or Weekday matches it.
 */
export function calendarCron(c: Calendar): string {
  const field = (v: number | undefined) => (v === undefined ? "*" : String(v));
  return [field(c.minute), field(c.hour), field(c.day), field(c.month), field(c.weekday)].join(" ");
}

/** The trigger as its definition writes it: `StartCalendarInterval Hour=3 Minute=15`, or `StartInterval 3600`. */
export function writtenTrigger(trigger: SystemScheduleTrigger): string {
  if (trigger.kind === "interval") return `StartInterval ${trigger.intervalSeconds ?? 0}`;
  const c = trigger.calendar ?? {};
  const keys = CALENDAR_KEYS.filter(([k]) => c[k] !== undefined).map(([k, name]) => `${name}=${c[k]}`);
  return ["StartCalendarInterval", ...(keys.length ? keys : ["{}"])].join(" ");
}

/**
 * The trigger in plain language, in the given language: a calendar interval as the schedule builder describes a cron
 * expression, an interval in its largest whole unit. Undefined for a calendar interval no cron expression holds, such
 * as an hour of 25, which launchd never fires on.
 */
export function describeTrigger(trigger: SystemScheduleTrigger, lang: string): string | undefined {
  if (trigger.kind === "calendar") return describeCron(calendarCron(trigger.calendar ?? {}), lang);
  const seconds = trigger.intervalSeconds ?? 0;
  const t = i18n.getFixedT(lang);
  const [unit, size] = RUN_INTERVAL_UNITS.find(([, size]) => seconds >= size && seconds % size === 0) ?? ["seconds", 1];
  return t(`systemSchedules.interval.${unit}`, { count: seconds / size });
}

/** The units an interval is described in, largest first, with their seconds: its largest whole one, else seconds. */
export const RUN_INTERVAL_UNITS = [
  ["days", 86400],
  ["hours", 3600],
  ["minutes", 60],
  ["seconds", 1],
] as const;

export type ScopeFilter = "" | SystemSchedule["scope"];
export type EnabledFilter = "" | "enabled" | "disabled";

/**
 * The entries the search and filters keep: a search matches the label or the program, ignoring case, and the filters
 * keep one scope or one state.
 */
export function filterSchedules(entries: SystemSchedule[], search: string, scope: ScopeFilter, enabled: EnabledFilter): SystemSchedule[] {
  const q = search.trim().toLocaleLowerCase();
  return entries.filter(
    (e) =>
      (!q || e.label.toLocaleLowerCase().includes(q) || e.program.toLocaleLowerCase().includes(q)) &&
      (!scope || e.scope === scope) &&
      (!enabled || e.enabled === (enabled === "enabled")),
  );
}
