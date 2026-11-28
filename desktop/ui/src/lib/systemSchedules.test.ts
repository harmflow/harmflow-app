// The system schedules screen's reading of a trigger, as written and in plain language in each of the interface's
// languages, and its search and filters. When a calendar interval fires is the daemon's, app › TestNextCalendarRun's;
// the description follows the same reading, through the schedule builder's description of a cron expression.
import { describe, expect, it } from "vitest";
import type { SystemSchedule, SystemScheduleTrigger } from "../api/types";
import "../i18n";
import { calendarCron, describeTrigger, filterSchedules, writtenTrigger } from "./systemSchedules";

const calendar = (c: NonNullable<SystemScheduleTrigger["calendar"]>): SystemScheduleTrigger => ({ kind: "calendar", calendar: c });
const interval = (seconds: number): SystemScheduleTrigger => ({ kind: "interval", intervalSeconds: seconds });

describe("calendar intervals", () => {
  it.each<[NonNullable<SystemScheduleTrigger["calendar"]>, string]>([
    [{}, "* * * * *"],
    [{ hour: 3, minute: 15 }, "15 3 * * *"],
    [{ weekday: 7, hour: 9, minute: 0 }, "0 9 * * 7"],
    [{ day: 1, month: 6, hour: 2, minute: 30 }, "30 2 1 6 *"],
  ])("reads %o as cron's %s, a missing key a wildcard", (c, cron) => {
    expect(calendarCron(c)).toBe(cron);
  });
});

describe("a trigger as written", () => {
  it.each<[SystemScheduleTrigger, string]>([
    [calendar({ hour: 3, minute: 15 }), "StartCalendarInterval Minute=15 Hour=3"],
    [calendar({ weekday: 7, hour: 9, minute: 0 }), "StartCalendarInterval Minute=0 Hour=9 Weekday=7"],
    [calendar({}), "StartCalendarInterval {}"],
    [interval(3600), "StartInterval 3600"],
  ])("writes %o as %s", (trigger, text) => {
    expect(writtenTrigger(trigger)).toBe(text);
  });
});

describe("a trigger in plain language", () => {
  it.each<[string, SystemScheduleTrigger, string]>([
    ["en-US", calendar({ hour: 3, minute: 15 }), "At 03:15"],
    ["pt-BR", calendar({ hour: 3, minute: 15 }), "Às 03:15"],
    ["es-ES", calendar({ hour: 3, minute: 15 }), "A las 03:15"],
    ["en-US", calendar({ weekday: 7, hour: 9, minute: 0 }), "At 09:00, on Sundays"],
    ["en-US", calendar({ minute: 0 }), "At minute 0 of every hour"],
    ["en-US", calendar({}), "Every minute"],
    ["en-US", interval(3600), "Every hour"],
    ["pt-BR", interval(3600), "A cada hora"],
    ["es-ES", interval(3600), "Cada hora"],
    ["en-US", interval(86400 * 7), "Every 7 days"],
    ["pt-BR", interval(900), "A cada 15 minutos"],
    ["es-ES", interval(90), "Cada 90 segundos"],
    ["en-US", interval(1), "Every second"],
  ])("in %s, describes %o as %s", (lang, trigger, text) => {
    expect(describeTrigger(trigger, lang)).toBe(text);
  });

  it("has no description for a calendar interval launchd never fires on", () => {
    expect(describeTrigger(calendar({ hour: 25 }), "en-US")).toBeUndefined();
  });
});

describe("search and filters", () => {
  const entry = (label: string, program: string, scope: SystemSchedule["scope"], enabled: boolean): SystemSchedule => ({
    label,
    program,
    scope,
    enabled,
    source: "launchd",
    path: `/x/${label}.plist`,
    arguments: [],
    environmentNames: [],
    triggers: [interval(60)],
  });
  const entries = [
    entry("com.example.backup", "/usr/bin/backup", "user", true),
    entry("com.vendor.Updater", "/opt/vendor/update", "system", true),
    entry("com.vendor.scan", "/opt/scanner/Scan", "system", false),
  ];
  const labels = (list: SystemSchedule[]) => list.map((e) => e.label);

  it("matches the search in the name or the program, whatever the case", () => {
    expect(labels(filterSchedules(entries, "updater", "", ""))).toEqual(["com.vendor.Updater"]);
    expect(labels(filterSchedules(entries, "  SCAN ", "", ""))).toEqual(["com.vendor.scan"]);
    expect(labels(filterSchedules(entries, "opt/", "", ""))).toEqual(["com.vendor.Updater", "com.vendor.scan"]);
    expect(labels(filterSchedules(entries, "", "", ""))).toEqual(labels(entries));
  });

  it("keeps one scope or one state, and both with the search", () => {
    expect(labels(filterSchedules(entries, "", "user", ""))).toEqual(["com.example.backup"]);
    expect(labels(filterSchedules(entries, "", "system", "enabled"))).toEqual(["com.vendor.Updater"]);
    expect(labels(filterSchedules(entries, "", "", "disabled"))).toEqual(["com.vendor.scan"]);
    expect(labels(filterSchedules(entries, "vendor", "system", "disabled"))).toEqual(["com.vendor.scan"]);
  });
});
