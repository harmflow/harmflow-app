// @vitest-environment happy-dom
// Drives the System schedules screen in a DOM against a stand-in for the daemon's local API. The screen reads
// GET /system-schedules when it opens and when the user refreshes, and shows the time of each reading; it lists every
// field the daemon serves of an entry, a value it could not give as not available, each trigger as written and in plain
// language in the interface's language; it says how many of macOS's own entries are hidden and reads them when asked;
// it searches by name and program and filters by scope and state; it reports what could not be read beside the
// entries; and it says so when the system has none of the sources. It sends no request but those readings. Which jobs
// the daemon lists, and that reading them changes nothing, is app › TestSystemSchedules's and itest ›
// TestSystemSchedulesAreReadOnly's.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import type { SystemSchedules } from "../api/types";
import i18n from "../i18n";
import { formatDateTime } from "../lib/format";
import { SystemSchedulesScreen } from "./SystemSchedulesScreen";

// The daemon as the client sees it: GET /system-schedules answers `reading`, or `hiddenReading` with includeHidden,
// or fails while `failing`; every request it received.
const daemon = vi.hoisted(() => ({
  reading: undefined as unknown,
  hiddenReading: undefined as unknown,
  failing: false,
  requests: [] as string[],
}));
vi.mock("../api/transport", () => ({
  isTauri: () => false,
  EVENT_TYPES: [],
  transport: {
    mode: "http",
    request: async (method: string, path: string) => {
      daemon.requests.push(`${method} ${path}`);
      if (method !== "GET" || !path.startsWith("/system-schedules")) return { status: 404, body: null };
      if (daemon.failing) return { status: 500, body: { error: { code: "internal", message: "the daemon failed" } } };
      return { status: 200, body: path.includes("includeHidden=true") ? daemon.hiddenReading : daemon.reading };
    },
    requestText: async () => ({ status: 404, text: "" }),
    stream: () => () => {},
  },
}));

const readAt = "2026-10-20T08:00:00Z";
const nextRunAt = "2026-10-20T09:30:00Z";

const reading: SystemSchedules = {
  readAt,
  sourcesPresent: true,
  hiddenCount: 2,
  entries: [
    {
      label: "com.example.backup",
      source: "launchd",
      scope: "user",
      path: "/Users/me/Library/LaunchAgents/com.example.backup.plist",
      program: "/usr/bin/backup",
      arguments: ["--token", "[REDACTED]"],
      environmentNames: ["API_KEY", "PATH"],
      triggers: [
        { kind: "calendar", calendar: { hour: 9, minute: 30 } },
        { kind: "calendar", calendar: { weekday: 7, hour: 6, minute: 0 } },
      ],
      enabled: true,
      nextRunAt,
      lastExitCode: 0,
    },
    {
      label: "com.vendor.updater",
      source: "launchd",
      scope: "system",
      path: "/Library/LaunchDaemons/com.vendor.updater.plist",
      program: "/opt/vendor/update",
      arguments: [],
      environmentNames: [],
      triggers: [{ kind: "interval", intervalSeconds: 3600 }],
      enabled: false,
      lastExitCode: -9,
    },
  ],
  unreadable: [
    { path: "/Library/LaunchDaemons/com.vendor.private.plist", kind: "entry", reason: "not_permitted", detail: "permission denied" },
    { path: "/Users/me/Library/LaunchAgents", kind: "location", reason: "read_failed" },
  ],
};

const hiddenReading: SystemSchedules = {
  ...reading,
  readAt: "2026-10-20T08:05:00Z",
  hiddenCount: 0,
  entries: [
    ...reading.entries,
    {
      label: "com.apple.shipped",
      source: "launchd",
      scope: "system",
      path: "/System/Library/LaunchDaemons/com.apple.shipped.plist",
      program: "/usr/libexec/shipped",
      arguments: [],
      environmentNames: [],
      triggers: [{ kind: "interval", intervalSeconds: 86400 }],
      enabled: true,
    },
  ],
};

let root: Root | undefined;
let host: HTMLElement | undefined;

beforeAll(async () => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  await i18n.changeLanguage("en-US");
});

afterEach(async () => {
  act(() => root?.unmount());
  host?.remove();
  root = host = undefined;
  daemon.reading = reading;
  daemon.hiddenReading = hiddenReading;
  daemon.failing = false;
  daemon.requests.length = 0;
  await i18n.changeLanguage("en-US");
});

daemon.reading = reading;
daemon.hiddenReading = hiddenReading;

/** Lets the stand-in daemon's answers arrive and React render them. */
const settle = () => act(() => new Promise<void>((resolve) => setImmediate(resolve)));

async function open() {
  host = document.body.appendChild(document.createElement("div"));
  root = createRoot(host);
  await act(async () => root!.render(<SystemSchedulesScreen />));
  await settle();
}

const rows = () => [...host!.querySelectorAll<HTMLTableRowElement>("tbody tr")];
const labels = () => rows().map((r) => r.querySelector("td:nth-child(1) strong")?.textContent);
const rowOf = (label: string) => rows().find((r) => r.querySelector("td:nth-child(1) strong")?.textContent === label)!;
const cell = (row: HTMLTableRowElement, column: number) => row.querySelector(`td:nth-child(${column})`)!;
const button = (text: string) => [...host!.querySelectorAll<HTMLButtonElement>("button")].find((b) => b.textContent === text);
const text = () => host!.textContent ?? "";

async function click(target: HTMLElement) {
  await act(async () => target.click());
  await settle();
}

async function choose(label: string, value: string) {
  const select = host!.querySelector<HTMLSelectElement>(`select[aria-label="${label}"]`)!;
  const setValue = Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value")!.set!;
  await act(async () => {
    setValue.call(select, value);
    select.dispatchEvent(new Event("change", { bubbles: true }));
  });
}

async function search(value: string) {
  const input = host!.querySelector<HTMLInputElement>('input[aria-label="Search"]')!;
  const setValue = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
  await act(async () => {
    setValue.call(input, value);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

describe("System schedules screen", () => {
  it("reads the system schedules once as it opens, and lists every field of each entry the daemon served", async () => {
    await open();
    expect(daemon.requests).toEqual(["GET /system-schedules"]);
    expect(labels()).toEqual(["com.example.backup", "com.vendor.updater"]);
    expect(text()).toContain(`Read ${formatDateTime(readAt, "en-US")}`);

    const backup = rowOf("com.example.backup");
    expect(cell(backup, 1).textContent).toContain("/Users/me/Library/LaunchAgents/com.example.backup.plist");
    expect(cell(backup, 2).textContent).toBe("Yourslaunchd");
    expect(cell(backup, 3).textContent).toBe("/usr/bin/backup --token [REDACTED]Environment: API_KEY, PATH");
    expect([...cell(backup, 4).querySelectorAll(".system-schedules__trigger")].map((t) => t.textContent)).toEqual([
      "At 09:30StartCalendarInterval Minute=30 Hour=9",
      "At 06:00, on SundaysStartCalendarInterval Minute=0 Hour=6 Weekday=7",
    ]);
    expect(cell(backup, 5).textContent).toBe("Enabled");
    expect(cell(backup, 6).textContent).toBe(formatDateTime(nextRunAt, "en-US"));
    // launchd records no time of a run, so the last run is not available; its result is.
    expect(cell(backup, 7).textContent).toBe("Not availableExit 0");

    const updater = rowOf("com.vendor.updater");
    expect(cell(updater, 2).textContent).toBe("Systemlaunchd");
    expect(cell(updater, 4).textContent).toBe("Every hourStartInterval 3600");
    expect(cell(updater, 5).textContent).toBe("Disabled");
    expect(cell(updater, 6).textContent).toBe("Not available");
    expect(cell(updater, 7).textContent).toBe("Not availableSignal 9");
  });

  it("describes each schedule in the interface's language", async () => {
    for (const [lang, first, interval, notAvailable] of [
      ["pt-BR", "Às 09:30", "A cada hora", "Indisponível"],
      ["es-ES", "A las 09:30", "Cada hora", "No disponible"],
    ] as const) {
      await act(async () => void i18n.changeLanguage(lang));
      await open();
      expect(cell(rowOf("com.example.backup"), 4).querySelector(".system-schedules__trigger div")!.textContent).toBe(first);
      expect(cell(rowOf("com.vendor.updater"), 4).textContent).toContain(interval);
      expect(cell(rowOf("com.vendor.updater"), 6).textContent).toBe(notAvailable);
      act(() => root!.unmount());
      host!.remove();
    }
    root = host = undefined;
  });

  it("says how many of macOS's own entries it hides, reads them when asked, and hides them again", async () => {
    await open();
    expect(text()).toContain("2 entries of macOS itself are hidden.");
    await click(button("Show them")!);
    expect(daemon.requests).toEqual(["GET /system-schedules", "GET /system-schedules?includeHidden=true"]);
    expect(labels()).toEqual(["com.example.backup", "com.vendor.updater", "com.apple.shipped"]);
    expect(text()).not.toContain("of macOS itself");

    await click(button("Hide macOS's own entries")!);
    expect(daemon.requests.at(-1)).toBe("GET /system-schedules");
    expect(labels()).toEqual(["com.example.backup", "com.vendor.updater"]);
  });

  it("searches by name and by program, and filters by scope and by state, with no new reading", async () => {
    await open();
    await search("BACKUP");
    expect(labels()).toEqual(["com.example.backup"]);
    await search("/opt/vendor");
    expect(labels()).toEqual(["com.vendor.updater"]);
    await search("nothing like it");
    expect(labels()).toEqual([]);
    expect(text()).toContain("No entry matches the search and filters.");
    await search("");

    await choose("Scope", "user");
    expect(labels()).toEqual(["com.example.backup"]);
    await choose("Scope", "system");
    expect(labels()).toEqual(["com.vendor.updater"]);
    await choose("Scope", "");
    await choose("State", "disabled");
    expect(labels()).toEqual(["com.vendor.updater"]);
    await choose("State", "enabled");
    expect(labels()).toEqual(["com.example.backup"]);
    expect(daemon.requests).toEqual(["GET /system-schedules"]);
  });

  it("reads again when the user refreshes, and shows the time of the new reading", async () => {
    await open();
    daemon.reading = { ...reading, readAt: "2026-10-20T08:10:00Z", entries: reading.entries.slice(0, 1) };
    await click(host!.querySelector<HTMLButtonElement>('button[aria-label="Refresh"]')!);
    expect(daemon.requests).toEqual(["GET /system-schedules", "GET /system-schedules"]);
    expect(labels()).toEqual(["com.example.backup"]);
    expect(text()).toContain(`Read ${formatDateTime("2026-10-20T08:10:00Z", "en-US")}`);
  });

  it("reports each place and definition it could not read, with its path and why, beside the entries", async () => {
    await open();
    const report = host!.querySelector(".system-schedules__unreadable")!;
    expect([...report.querySelectorAll("li")].map((li) => li.textContent)).toEqual([
      "/Library/LaunchDaemons/com.vendor.private.plist — your user may not read this definition (permission denied)",
      "/Users/me/Library/LaunchAgents — this folder could not be read",
    ]);
    expect(text()).toContain("2 items could not be read. Every other entry is shown.");
    expect(labels()).toHaveLength(2);
  });

  it("says so when the system has none of the sources", async () => {
    daemon.reading = { readAt, sourcesPresent: false, hiddenCount: 0, entries: [], unreadable: [] };
    await open();
    expect(text()).toContain("This system has none of the schedulers HarmFlow reads.");
    expect(host!.querySelector("table")).toBeNull();
  });

  it("says when there is no schedule, and shows the daemon's error when the reading fails", async () => {
    daemon.reading = { readAt, sourcesPresent: true, hiddenCount: 0, entries: [], unreadable: [] };
    await open();
    expect(text()).toContain("No system schedule with a time trigger.");
    expect(text()).not.toContain("of macOS itself");

    daemon.failing = true;
    await click(host!.querySelector<HTMLButtonElement>('button[aria-label="Refresh"]')!);
    expect(host!.querySelector(".banner")?.textContent).toContain("the daemon failed");
  });
});
