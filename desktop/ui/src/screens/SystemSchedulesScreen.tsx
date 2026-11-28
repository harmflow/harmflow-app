// The jobs the operating system's own scheduler starts on a time trigger — launchd's on macOS — shown and never
// changed. The daemon reads them when the screen opens and when the user refreshes; the screen shows what it served,
// keeps nothing of it, and offers no action on a job: none is a HarmFlow task.
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { api } from "../api/client";
import type { SystemSchedule, SystemSchedules } from "../api/types";
import { Banner, Button, Chip, EmptyState, IconButton, Select, TextInput } from "../components/ui";
import { errorMessage } from "../lib/errorMessage";
import { formatDateTime, formatNumber } from "../lib/format";
import { describeTrigger, filterSchedules, writtenTrigger, type EnabledFilter, type ScopeFilter } from "../lib/systemSchedules";

/** One row of the list: every field the daemon served of a job, a value it could not give shown as not available. */
function ScheduleRow({ entry }: { entry: SystemSchedule }) {
  const { t, i18n } = useTranslation();
  const lang = i18n.language;
  const notAvailable = <span className="muted">{t("systemSchedules.notAvailable")}</span>;
  return (
    <tr>
      <td>
        <strong>{entry.label}</strong>
        <div className="mono muted small" title={entry.path}>
          {entry.path}
        </div>
      </td>
      <td>
        {t(`systemSchedules.scope.${entry.scope}`)}
        <div className="muted small">{t(`systemSchedules.source.${entry.source}`)}</div>
      </td>
      <td className="system-schedules__program">
        <div className="mono small">{[entry.program, ...entry.arguments].join(" ") || "—"}</div>
        {entry.environmentNames.length ? (
          <div className="muted small">{t("systemSchedules.environment", { names: entry.environmentNames.join(", ") })}</div>
        ) : null}
      </td>
      <td>
        {entry.triggers.map((trigger, i) => (
          <div key={i} className="system-schedules__trigger">
            <div>{describeTrigger(trigger, lang) ?? notAvailable}</div>
            <div className="mono muted small">{writtenTrigger(trigger)}</div>
          </div>
        ))}
      </td>
      <td>
        <Chip tone={entry.enabled ? "success" : "neutral"}>{entry.enabled ? t("common.enabled") : t("common.disabled")}</Chip>
      </td>
      <td className="mono small">{entry.nextRunAt ? formatDateTime(entry.nextRunAt, lang) : notAvailable}</td>
      <td className="small">
        <div className="mono">{entry.lastRunAt ? formatDateTime(entry.lastRunAt, lang) : notAvailable}</div>
        <div>
          {entry.lastExitCode === undefined ? (
            notAvailable
          ) : (
            <Chip tone={entry.lastExitCode === 0 ? "success" : "danger"}>
              {entry.lastExitCode < 0
                ? t("systemSchedules.signal", { signal: -entry.lastExitCode })
                : t("systemSchedules.exitCode", { code: entry.lastExitCode })}
            </Chip>
          )}
        </div>
      </td>
    </tr>
  );
}

export function SystemSchedulesScreen() {
  const { t, i18n } = useTranslation();
  const lang = i18n.language;
  const [reading, setReading] = useState<SystemSchedules | undefined>();
  const [error, setError] = useState<string | undefined>();
  const [loading, setLoading] = useState(false);
  const [includeHidden, setIncludeHidden] = useState(false);
  const [search, setSearch] = useState("");
  const [scope, setScope] = useState<ScopeFilter>("");
  const [enabled, setEnabled] = useState<EnabledFilter>("");
  // The latest read; an answer to an earlier one that comes after it is dropped.
  const latest = useRef(0);

  const read = useCallback(async (hidden: boolean) => {
    const n = ++latest.current;
    setLoading(true);
    try {
      const r = await api.systemSchedules(hidden);
      if (n !== latest.current) return;
      setReading(r);
      setError(undefined);
    } catch (e) {
      if (n === latest.current) setError(errorMessage(e));
    } finally {
      if (n === latest.current) setLoading(false);
    }
  }, []);

  // Read when the screen opens, and when the user shows or hides the operating system's own jobs.
  useEffect(() => {
    void read(includeHidden);
  }, [read, includeHidden]);

  const shown = useMemo(() => filterSchedules(reading?.entries ?? [], search, scope, enabled), [reading, search, scope, enabled]);
  const hidden = reading?.hiddenCount ?? 0;

  if (reading && !reading.sourcesPresent) {
    return (
      <div className="screen">
        <div className="panel">
          <EmptyState icon="clock" title={t("systemSchedules.noSources")} hint={t("systemSchedules.noSourcesHint")} />
        </div>
      </div>
    );
  }

  return (
    <div className="screen">
      <div className="filters">
        <TextInput
          className="filters__search"
          placeholder={t("systemSchedules.searchPlaceholder")}
          value={search}
          onChange={(e) => setSearch(e.target.value)}
          aria-label={t("common.search")}
        />
        <Select value={scope} onChange={(e) => setScope(e.target.value as ScopeFilter)} aria-label={t("systemSchedules.columns.scope")}>
          <option value="">{t("systemSchedules.anyScope")}</option>
          <option value="user">{t("systemSchedules.scope.user")}</option>
          <option value="system">{t("systemSchedules.scope.system")}</option>
        </Select>
        <Select value={enabled} onChange={(e) => setEnabled(e.target.value as EnabledFilter)} aria-label={t("systemSchedules.columns.enabled")}>
          <option value="">{t("systemSchedules.anyState")}</option>
          <option value="enabled">{t("common.enabled")}</option>
          <option value="disabled">{t("common.disabled")}</option>
        </Select>
        <IconButton icon="refresh" label={t("common.refresh")} className="icon-btn--framed" disabled={loading} onClick={() => void read(includeHidden)} />
      </div>

      <div className="system-schedules__meta">
        <span className="muted small">
          {reading ? t("systemSchedules.readAt", { time: formatDateTime(reading.readAt, lang) }) : loading ? t("common.loading") : null}
        </span>
        {includeHidden ? (
          <Button onClick={() => setIncludeHidden(false)}>{t("systemSchedules.hideSystem")}</Button>
        ) : hidden > 0 ? (
          <>
            <span className="muted small">{t("systemSchedules.hiddenCount", { count: hidden, n: formatNumber(hidden, lang) })}</span>
            <Button onClick={() => setIncludeHidden(true)}>{t("systemSchedules.showSystem")}</Button>
          </>
        ) : null}
      </div>

      {error ? <Banner tone="danger">{error}</Banner> : null}

      {reading?.unreadable.length ? (
        <Banner tone="warning" icon="alert">
          <div>{t("systemSchedules.unreadableTitle", { count: reading.unreadable.length })}</div>
          <ul className="system-schedules__unreadable">
            {reading.unreadable.map((u) => (
              <li key={u.path}>
                <span className="mono">{u.path}</span> — {t(`systemSchedules.unreadable.${u.kind}.${u.reason}`)}
                {u.detail ? <span className="muted"> ({u.detail})</span> : null}
              </li>
            ))}
          </ul>
        </Banner>
      ) : null}

      <div className="panel panel--table">
        {shown.length === 0 ? (
          loading && !reading ? null : (
            <EmptyState icon="clock" title={reading?.entries.length ? t("systemSchedules.noMatch") : t("systemSchedules.empty")} />
          )
        ) : (
          <div className="table__scroll">
            <table className="table">
              <thead>
                <tr>
                  <th>{t("systemSchedules.columns.label")}</th>
                  <th>{t("systemSchedules.columns.scope")}</th>
                  <th>{t("systemSchedules.columns.program")}</th>
                  <th>{t("systemSchedules.columns.schedule")}</th>
                  <th>{t("systemSchedules.columns.enabled")}</th>
                  <th>{t("systemSchedules.columns.nextRun")}</th>
                  <th>{t("systemSchedules.columns.lastRun")}</th>
                </tr>
              </thead>
              <tbody>
                {shown.map((e) => (
                  <ScheduleRow key={e.path} entry={e} />
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>
    </div>
  );
}
