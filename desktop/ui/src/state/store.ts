// The dashboard's view of the daemon. The daemon decides and the dashboard asks: everything here is fetched from the
// local API or derived from its events, and recovered after any reconnection.
import { useSyncExternalStore } from "react";
import { ApiError, api } from "../api/client";
import { native } from "../api/native";
import { transport, type ConnectionState } from "../api/transport";
import type {
  Catalog,
  Diagnostics,
  Execution,
  ExecutionSummary,
  GitHubRateLimit,
  Harness,
  HarmflowEvent,
  Health,
  Notification,
  Queue,
  Settings,
  Spend,
  Stats,
  SystemGauges,
  TaskSummary,
  Template,
  Tool,
} from "../api/types";

export interface State {
  connection: ConnectionState;
  /** null while unknown; false once the shell confirmed no daemon answers. */
  daemonRunning: boolean | null;
  health?: Health;
  lastUpdate?: number;
  stats?: Stats;
  /** The current month's spend per day, for the Overview's band; undefined until read. */
  spend?: Spend;
  /** The gauges of the sidebar foot, read only while it shows them; undefined from a daemon without /system. */
  system?: SystemGauges;
  /** GitHub's count of the gh login's hourly limits, read only while the sidebar shows it; undefined while unknown. */
  github?: GitHubRateLimit;
  active: ExecutionSummary[];
  recent: ExecutionSummary[];
  queue?: Queue;
  tasks: TaskSummary[];
  tasksLoaded: boolean;
  settings?: Settings;
  harnesses: Harness[];
  /** The harnesses whose check Detect again still waits for, by id; null while no detection it asked for runs. */
  redetecting: string[] | null;
  tools: Tool[];
  catalog?: Catalog;
  /** The task templates, in the daemon's order, the invalid ones included. */
  templates?: Template[];
  diagnostics?: Diagnostics;
  unread: Notification[];
  events: Record<string, HarmflowEvent[]>;
  logExpired: Record<string, boolean>;
  details: Record<string, Execution>;
  lastEventId: number;
  /** Per task, the id of the latest event saying its file changed outside the dashboard. */
  externalChanges: Record<string, number>;
  appVersion: string;
  /** The commit the interface was built from; empty without git information. */
  appCommit: string;
  /** When the interface was built, in ISO 8601; empty without a build time. */
  appBuiltAt: string;
  /** Where the latest request to restart the daemon on this window's build stands; idle without one. */
  daemonRestart: DaemonRestart;
  /** The latest event that asked the interface to show something: a navigation target, a Settings section included. */
  navigation?: NavigationTarget & { nonce: number };
  /** What History showed when the user left it, for its next visit; undefined until it is first opened. */
  history?: HistoryKept;
}

/** History's filters as the user set them, the search text as typed. */
export interface HistoryFilters {
  status: string;
  taskId: string;
  trigger: string;
  search: string;
  from: string;
  to: string;
}

/**
 * What History showed, kept in memory until the app quits and never written to disk, so that opening it again shows it
 * at once and then brings it up to date.
 */
export interface HistoryKept {
  filters: HistoryFilters;
  /** The rows shown, the pages Load more added included. */
  rows: ExecutionSummary[];
  total?: number;
  exhausted: boolean;
  /** The last event id read when the latest fetch of the rows from their first page began; null before one ended. */
  eventId: number | null;
  /**
   * Whether the rows may not be the filters' as the daemon holds them though no event came since: the filters changed
   * and no fetch under them ended yet, or the connection was lost or the stream reported a gap, which may have hidden
   * events.
   */
  stale: boolean;
}

const NOTHING_KEPT: HistoryKept = {
  filters: { status: "", taskId: "", trigger: "", search: "", from: "", to: "" },
  rows: [],
  exhausted: false,
  eventId: null,
  stale: false,
};

/** What the interface is asked to show: an execution, or a screen, with a section of Settings when it names one. */
export type NavigationTarget = { executionId?: string; screen?: string; section?: string };

/** "refused": the daemon had executions running, so it was left running. */
export type DaemonRestart = "idle" | "restarting" | "refused";

const MAX_EVENTS_PER_EXECUTION = 5000;

/** The executions whose stored history the store read from its start; the stream alone brings only live events. */
const historyRead = new Set<string>();

let state: State = {
  connection: "connecting",
  daemonRunning: null,
  active: [],
  recent: [],
  tasks: [],
  tasksLoaded: false,
  harnesses: [],
  redetecting: null,
  tools: [],
  unread: [],
  events: {},
  logExpired: {},
  details: {},
  lastEventId: 0,
  externalChanges: {},
  appVersion: __APP_VERSION__,
  appCommit: __APP_COMMIT__,
  appBuiltAt: __APP_BUILT_AT__,
  daemonRestart: "idle",
};

const listeners = new Set<() => void>();

function setState(patch: Partial<State> | ((s: State) => Partial<State>)) {
  const next = typeof patch === "function" ? patch(state) : patch;
  state = { ...state, ...next };
  listeners.forEach((l) => l());
}

export function getState(): State {
  return state;
}

export function useStore<T>(selector: (s: State) => T): T {
  const snapshot = () => selector(state);
  return useSyncExternalStore(
    (l) => {
      listeners.add(l);
      return () => listeners.delete(l);
    },
    snapshot,
    snapshot,
  );
}

/** Replaces part of the state directly; for tests that render screens from a known state. */
export function patchStateForTests(patch: Partial<State>) {
  setState(patch);
}

function touch() {
  setState({ lastUpdate: Date.now() });
}

async function settle<T>(p: Promise<T>): Promise<T | undefined> {
  try {
    return await p;
  } catch {
    return undefined;
  }
}

/** The refreshes the interface repeats on a clock of its own. */
export type PeriodicRefresh = "stats" | "system" | "github" | "health" | "executions" | "spend";

/** How many refreshes of each periodic kind still wait for the daemon's answer. */
const inFlight = new Map<PeriodicRefresh, number>();

/** Runs `refresh` as one of its kind in flight, until it ends. */
async function tracked(kind: PeriodicRefresh, refresh: () => Promise<void>): Promise<void> {
  inFlight.set(kind, (inFlight.get(kind) ?? 0) + 1);
  try {
    await refresh();
  } finally {
    inFlight.set(kind, (inFlight.get(kind) ?? 1) - 1);
  }
}

/**
 * Runs `refresh` every `ms`, skipping each tick while a refresh of its kind still waits: against a daemon too busy to
 * answer, ticks would otherwise pile up requests it serves only once it answers again (#908). Returns the timer.
 */
export function every(kind: PeriodicRefresh, ms: number, refresh: () => Promise<void>): ReturnType<typeof setInterval> {
  return setInterval(() => {
    if (!inFlight.get(kind)) void refresh();
  }, ms);
}

/** The state the event stream reported last, which a daemon that answers again returns to. */
let streamConnection: ConnectionState = "connecting";

export const actions = {
  // Each part is set as soon as its own request ends, so a slow /stats delays only the stats. A request that fails
  // leaves its part as it was.
  refreshExecutions() {
    return tracked("executions", async () => {
      const part = async <K extends keyof State>(key: K, request: Promise<State[K]>) => {
        const value = await settle(request);
        if (value !== undefined) setState({ [key]: value } as Partial<State>);
        touch();
      };
      await Promise.all([
        part("active", api.executions({ active: true, limit: 50 })),
        part(
          "recent",
          api.executions({ limit: 12, status: "completed,no_work,out_of_quota,failed,cancelled,interrupted,needs_attention" }),
        ),
        part("queue", api.queue()),
        part("stats", api.stats()),
      ]);
    });
  },

  refreshStats() {
    return tracked("stats", async () => {
      const stats = await settle(api.stats());
      if (stats) setState({ stats });
    });
  },

  refreshSpend() {
    return tracked("spend", async () => {
      const spend = await settle(api.spend());
      if (spend) setState({ spend });
    });
  },

  // An older daemon answers /system with 404: its gauges are unknown. Any other failure leaves them as they were.
  refreshSystem() {
    return tracked("system", async () => {
      try {
        setState({ system: await api.system() });
      } catch (err) {
        if (err instanceof ApiError && err.status === 404) setState({ system: undefined });
      }
    });
  },

  // GitHub's count changes with every request made with the login, in HarmFlow or outside it, so a reading that fails,
  // an older daemon's 404 included, shows nothing rather than an old figure. The daemon itself leaves out a bucket it
  // cannot read.
  refreshGitHub() {
    return tracked("github", async () => {
      try {
        setState({ github: await api.githubRateLimit() });
      } catch {
        setState({ github: undefined });
      }
    });
  },

  // A daemon that does not answer is told apart from one that is gone: the shell reads a timed-out check against a
  // live pid as not answering, and anything else that fails as stopped. A daemon whose health reads starting is still
  // loading its state, every other route answering 503 meanwhile. Once the daemon answers again, or has started, the
  // connection returns to the state the event stream reported last.
  refreshHealth() {
    return tracked("health", async () => {
      try {
        const health = await api.health();
        setState((s) => ({
          health,
          daemonRunning: true,
          ...(health.status === "starting"
            ? { connection: "starting" as const }
            : s.connection === "not_answering" || s.connection === "starting"
              ? { connection: streamConnection }
              : {}),
        }));
      } catch {
        if (native.available) {
          const status = await settle(native.daemonStatus());
          if (status?.notAnswering) setState({ daemonRunning: true, connection: "not_answering" });
          else if (status && !status.running) setState({ daemonRunning: false, connection: "daemon_stopped" });
        }
      }
    });
  },

  async refreshTasks() {
    const tasks = await settle(api.tasks());
    if (tasks) setState({ tasks, tasksLoaded: true });
  },

  async refreshSettings() {
    const [settings, diagnostics] = await Promise.all([settle(api.settings()), settle(api.diagnostics())]);
    setState((s) => ({ settings: settings ?? s.settings, diagnostics: diagnostics ?? s.diagnostics }));
    if (settings) {
      void native.setTrayEnabled(settings.trayEnabled);
      void native.setKeepTrayOnQuit(settings.keepTrayOnQuit);
    }
    return settings;
  },

  async refreshHarnesses() {
    const [harnesses, tools] = await Promise.all([settle(api.harnesses()), settle(api.tools())]);
    setState((s) => ({ harnesses: harnesses ?? s.harnesses, tools: tools ?? s.tools }));
  },

  /**
   * Detect again: the daemon answers at once and detects every harness on its own, announcing each result with
   * harness.checked. The detection reads as running until each harness listed has announced one, or the connection to
   * the daemon is lost. A request the daemon refuses, or that fails, ends it and is thrown.
   */
  async redetectHarnesses() {
    if (state.redetecting) return;
    const ids = state.harnesses.map((h) => h.id);
    setState({ redetecting: ids.length > 0 ? ids : null });
    try {
      const [harnesses, tools] = await Promise.all([api.refreshHarnesses(), settle(api.tools())]);
      setState((s) => ({ harnesses, tools: tools ?? s.tools }));
    } catch (err) {
      setState({ redetecting: null });
      throw err;
    }
  },

  async refreshCatalog() {
    const catalog = await settle(api.catalog());
    if (catalog) setState({ catalog });
  },

  async refreshTemplates() {
    const templates = await settle(api.templates());
    if (templates) setState({ templates });
  },

  async refreshNotifications() {
    const unread = await settle(api.notifications(true));
    if (unread) setState({ unread });
  },

  async markRead(ids?: string[]) {
    await settle(api.markNotificationsRead(ids));
    setState((s) => ({ unread: ids ? s.unread.filter((n) => !ids.includes(n.id)) : [] }));
  },

  async refreshAll() {
    await Promise.all([
      actions.refreshHealth(),
      actions.refreshExecutions(),
      actions.refreshSpend(),
      actions.refreshTasks(),
      actions.refreshSettings(),
      actions.refreshHarnesses(),
      actions.refreshCatalog(),
      actions.refreshTemplates(),
      actions.refreshNotifications(),
    ]);
  },

  /**
   * Replaces the daemon with this bundle's: asks it to stop without force, then starts this bundle's harmflowd once its
   * process exits. A daemon with executions running refuses and keeps running; nothing asks it again with force.
   * Only a click calls this: another window or `make update-app` may own the daemon. Other failures are thrown.
   */
  async restartDaemon() {
    if (state.daemonRestart === "restarting") return;
    const pid = state.health?.pid;
    setState({ daemonRestart: "restarting" });
    try {
      await api.stopDaemon(false);
    } catch (err) {
      const refused = err instanceof ApiError && err.status === 409;
      setState({ daemonRestart: refused ? "refused" : "idle" });
      if (refused) return;
      throw err;
    }
    try {
      await native.startDaemon(pid);
      await actions.refreshAll();
    } finally {
      setState({ daemonRestart: "idle" });
    }
  },

  async loadExecution(id: string) {
    const detail = await settle(api.execution(id));
    if (detail) setState((s) => ({ details: { ...s.details, [id]: detail } }));
    return detail;
  },

  /**
   * Loads the stored events of an execution (replay): its whole history the first time, whatever live events the
   * stream already brought, which may follow events emitted before the dashboard opened; after the last one held from
   * then on.
   */
  async loadEvents(id: string) {
    const held = state.events[id] ?? [];
    const after = historyRead.has(id) && held.length ? held[held.length - 1].id : 0;
    try {
      const res = await api.executionEvents(id, after);
      historyRead.add(id);
      setState((s) => ({
        events: { ...s.events, [id]: mergeEvents(s.events[id] ?? [], res.events) },
        logExpired: { ...s.logExpired, [id]: res.logExpired },
      }));
    } catch {
      // The execution may be gone or the daemon unreachable; the next reconnection retries.
    }
  },

  navigate(target: NavigationTarget) {
    setState({ navigation: { ...target, nonce: Date.now() } });
  },

  /** Drops the navigation target once the interface took or ignored it, so it never fires later. */
  clearNavigation() {
    setState({ navigation: undefined });
  },

  /** Keeps part of what History shows, for its next visit in this app session. */
  keepHistory(patch: Partial<HistoryKept>) {
    setState((s) => ({ history: { ...NOTHING_KEPT, ...s.history, ...patch } }));
  },
};

function mergeEvents(held: HarmflowEvent[], incoming: HarmflowEvent[]): HarmflowEvent[] {
  if (incoming.length === 0) return held;
  const ids = new Set(held.map((e) => e.id));
  const merged = held.concat(incoming.filter((e) => !ids.has(e.id)));
  merged.sort((a, b) => a.id - b.id);
  return merged.length > MAX_EVENTS_PER_EXECUTION ? merged.slice(-MAX_EVENTS_PER_EXECUTION) : merged;
}

// Coalesces bursts of events into one refresh per area.
const timers = new Map<string, ReturnType<typeof setTimeout>>();
function debounce(key: string, fn: () => void, ms = 250) {
  const t = timers.get(key);
  if (t) clearTimeout(t);
  timers.set(
    key,
    setTimeout(() => {
      timers.delete(key);
      fn();
    }, ms),
  );
}

/**
 * Refetches whatever a gap in the stream may have hidden: lists, and the events of each execution held. History's kept
 * rows are fetched again on its next visit, whatever the events seen.
 */
function recover() {
  if (state.history) setState((s) => ({ history: s.history && { ...s.history, stale: true } }));
  void actions.refreshAll();
  for (const id of Object.keys(state.events)) void actions.loadEvents(id);
  for (const id of Object.keys(state.details)) void actions.loadExecution(id);
}

type NotificationHandler = (n: Notification) => void;
let onNotification: NotificationHandler = () => {};

export function setNotificationHandler(handler: NotificationHandler) {
  onNotification = handler;
}

function handleEvent(e: HarmflowEvent) {
  setState((s) => {
    const patch: Partial<State> = { lastEventId: Math.max(s.lastEventId, e.id), lastUpdate: Date.now() };
    if (e.executionId) {
      patch.events = { ...s.events, [e.executionId]: mergeEvents(s.events[e.executionId] ?? [], [e]) };
    }
    if (e.type === "task.changed_externally" && e.taskId) {
      patch.externalChanges = { ...s.externalChanges, [e.taskId]: e.id };
    }
    if (e.type === "harness.checked" && s.redetecting) {
      const left = s.redetecting.filter((id) => id !== e.harness);
      patch.redetecting = left.length > 0 ? left : null;
    }
    return patch;
  });

  const family = e.type.split(".")[0];
  if (family === "execution" || family === "firing" || e.type === "harness.switched") {
    debounce("executions", () => void actions.refreshExecutions());
  }
  // An attempt ended, its cost stamped, or an execution ended: the month's spend changed.
  if (e.type === "harness.exited" || (family === "execution" && e.type !== "execution.status_changed")) {
    debounce("spend", () => void actions.refreshSpend(), 500);
  }
  if (family === "task" || (family === "execution" && e.type !== "execution.status_changed")) {
    debounce("tasks", () => void actions.refreshTasks(), 400);
  }
  // A template of the user's was saved, changed or removed outside HarmFlow, or found invalid: the catalog changed.
  if (family === "template") {
    debounce("templates", () => void actions.refreshTemplates(), 400);
  }
  // A check ended, a sign-in started or ended, or a token was rejected or expires soon: read the inventory again,
  // without detecting again, which would announce another check.
  // The templates say whether their harness is ready, so they are read again with it.
  if (e.type === "harness.checked" || e.type.startsWith("harness.sign_in_") || e.type.startsWith("harness.token_")) {
    debounce("harnesses", () => void actions.refreshHarnesses());
    debounce("templates", () => void actions.refreshTemplates());
  }
  // Output lines change nothing in the record, and a program can print many of them.
  if (e.executionId && state.details[e.executionId] && e.type !== "harness.output" && e.type !== "script.output") {
    const id = e.executionId;
    debounce(`detail:${id}`, () => void actions.loadExecution(id), 500);
  }
  if (e.type === "notification.created") {
    const n = e.payload as unknown as Notification | undefined;
    void actions.refreshNotifications();
    if (n && n.id) onNotification(n);
  }
}

let started = false;

/** Opens the event stream and the periodic refreshes. Called once, at startup. */
export function startSync() {
  if (started) return;
  started = true;
  let previous: ConnectionState = "connecting";
  transport.stream({
    onEvent: handleEvent,
    onConnection: (connection) => {
      streamConnection = connection;
      // A daemon that does not answer, or is still starting, stays shown so while its stream only waits or reconnects,
      // never as reconnecting: only its answer, its start, or its stop replaces that state.
      const held = state.connection === "not_answering" || state.connection === "starting";
      const shown = held && connection !== "connected" && connection !== "daemon_stopped" ? state.connection : connection;
      // A lost connection may have missed a check's announcement, or the daemon stopped and ended the detection.
      setState(connection === "connected" ? { connection } : { connection: shown, redetecting: null });
      if (connection === "connected") {
        setState({ daemonRunning: true });
        if (previous !== "connected") recover();
      }
      if (connection === "daemon_stopped") setState({ daemonRunning: false });
      previous = connection;
    },
    onReplayGap: recover,
  });
  void native.appVersion().then((appVersion) => setState({ appVersion }));
  void actions.refreshAll();
  every("stats", 5000, actions.refreshStats);
  every("health", 10000, actions.refreshHealth);
  every("executions", 30000, actions.refreshExecutions);
  // Past midnight, today is a new day of the band, or of a new month.
  every("spend", 60000, actions.refreshSpend);
  void native.onNavigate((target) => actions.navigate(target));
}
