import { useTranslation } from "react-i18next";
import { Panel, Toggle } from "../../components/ui";
import { useStore } from "../../state/store";
import { SettingRow } from "./SettingRow";
import { usePatch } from "./usePatch";

/** Settings › Experimental: what is offered before it is ready to run by default. Today, the AI tools' own sandboxes. */
export function ExperimentalSection() {
  const { t } = useTranslation();
  const settings = useStore((s) => s.settings);
  const patch = usePatch();

  return (
    <Panel title={t("settings.subheads.sandbox")}>
      <SettingRow id="settings-harness-sandbox" label={t("settings.harnessSandbox")} hint={t("settings.harnessSandboxHint")}>
        <Toggle
          id="settings-harness-sandbox"
          checked={settings?.harnessSandbox ?? false}
          onChange={(v) => void patch({ harnessSandbox: v })}
        />
      </SettingRow>
    </Panel>
  );
}
