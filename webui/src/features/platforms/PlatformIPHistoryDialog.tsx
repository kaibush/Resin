import { useEffect, useRef, useState } from "react";
import { Button } from "../../components/ui/Button";
import { Input } from "../../components/ui/Input";
import { useI18n } from "../../i18n";
import type { IPHistoryEdit, PlatformIPHistory } from "./types";

export type IPHistoryAction = { kind: "edit" | "release" | "reset"; rows: PlatformIPHistory[] };
export type IPHistorySubmission =
  | { kind: "edit"; items: IPHistoryEdit[] }
  | { kind: "release"; ips: string[]; resetHistory: boolean }
  | { kind: "reset"; ip: string };

type Props = {
  action: IPHistoryAction;
  pending: boolean;
  error?: string;
  onClose: () => void;
  onSave: (submission: IPHistorySubmission) => void;
};

export function PlatformIPHistoryDialog({ action: { rows, kind }, pending, error, onClose, onSave }: Props) {
  const { t } = useI18n();
  const dialog = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const element = dialog.current;
    element?.showModal();
    return () => element?.close();
  }, []);
  const [values, setValues] = useState(() => rows.map((row) => String(row.historical_accounts)));
  const [release, setRelease] = useState(kind === "release");
  const [resetHistory, setResetHistory] = useState(kind === "reset");
  const editing = kind === "edit";
  const multiple = rows.length > 1;
  const edits: IPHistoryEdit[] = [];
  let activeLeases = 0;
  let valid = true;
  rows.forEach((row, index) => {
    if (editing) {
      const count = Number(values[index]);
      if (values[index].trim() === "" || !Number.isSafeInteger(count) || count < 0) {
        valid = false;
        return;
      }
      if (count === row.historical_accounts) return;
      edits.push({ egress_ip: row.egress_ip, historical_accounts: count });
    }
    activeLeases += row.active_accounts;
  });
  const canSave = !pending && (editing ? valid && edits.length > 0 : release || resetHistory);
  const title = editing ? t(multiple ? "批量修改历史不同账号数" : "修改历史不同账号数")
    : multiple ? t("批量释放并换 IP") : rows[0].egress_ip;

  function submit() {
    if (!canSave) return;
    if (editing) onSave({ kind: "edit", items: edits });
    else if (release) onSave({ kind: "release", ips: rows.map((row) => row.egress_ip), resetHistory });
    else onSave({ kind: "reset", ip: rows[0].egress_ip });
  }

  return <dialog ref={dialog} className="card modal-card ip-lease-dialog" aria-labelledby="ip-lease-action-title"
    onCancel={(event) => { event.preventDefault(); if (!pending) onClose(); }}>
    <form className="ip-lease-action-form" onSubmit={(event) => { event.preventDefault(); submit(); }}>
      <h3 id="ip-lease-action-title">{title}</h3>
      {editing && <>
        <p>{t("新数量用于历史均衡。已有账号继续去重，新账号从修改后的数量开始累计。")}</p>
        {multiple && <label className="ip-history-common-count">{t("统一设为")}
          <Input type="number" min={0} max={Number.MAX_SAFE_INTEGER} step={1} disabled={pending}
            placeholder={t("分别填写")} value={values.every((v) => v === values[0]) ? values[0] : ""}
            onChange={(e) => setValues(rows.map(() => e.target.value))} />
        </label>}
      </>}
      {(editing || multiple) ? <div className="ip-history-edit-list">
        <table>
          <thead><tr><th>{t("出口 IP")}</th><th>{t("当前计数")}</th><th>{t("活跃租约")}</th>
            {editing && <th>{t("新计数")}</th>}
          </tr></thead>
          <tbody>{rows.map((row, index) => <tr key={row.egress_ip}>
            <td>{row.egress_ip}</td><td>{row.historical_accounts}</td><td>{row.active_accounts}</td>
            {editing && <td><Input type="number" required min={0} max={Number.MAX_SAFE_INTEGER} step={1} disabled={pending}
              aria-label={t("{{ip}} 的新计数", { ip: row.egress_ip })} value={values[index]}
              onChange={(e) => setValues((old) => old.map((v, i) => i === index ? e.target.value : v))} /></td>}
          </tr>)}</tbody>
        </table>
      </div> : <p>{t("所有平台共有 {{history}} 个历史账号和 {{active}} 条活跃租约。", {
        history: rows[0].historical_accounts, active: activeLeases,
      })}</p>}
      {editing ? <p aria-live="polite">{t("将修改 {{ips}} 个出口的计数，并释放这些出口上的全部跨平台租约。当前显示 {{leases}} 条。", {
        ips: edits.length, leases: activeLeases,
      })}</p> : <>
        {!multiple && <label><input type="checkbox" checked={release} disabled={pending || !activeLeases}
          onChange={(e) => setRelease(e.target.checked)} /> {t("释放租约，下次请求换用其他出口 IP")}</label>}
        {multiple && <p>{t("所选出口当前共有 {{leases}} 条跨平台租约。", { leases: activeLeases })}</p>}
        <label><input type="checkbox" checked={resetHistory}
          disabled={pending || rows.every((row) => !row.historical_accounts && !row.recorded_accounts)}
          onChange={(e) => setResetHistory(e.target.checked)} /> {t("清零所选出口的跨平台历史记录")}</label>
        {resetHistory && <p className="muted">{t("清零立即生效，后续使用将重新累计。此操作不可撤销。")}</p>}
      </>}
      {(editing || release) && <p className="muted">{t("账号下次请求会跳过原 IP，并在曾用过的可用出口中优先选择历史账号数较少的 IP。只有原 IP 可用时，请求会返回无可用节点。")}</p>}
      {error && <p className="field-error" role="alert">{error}</p>}
      <div className="detail-actions">
        <Button variant="secondary" disabled={pending} onClick={onClose}>{t("取消")}</Button>
        <Button type="submit" variant="danger" disabled={!canSave}>
          {t(editing ? "保存数量并释放租约" : release ? (resetHistory ? "清零并释放租约" : "释放并换 IP") : "清零历史")}
        </Button>
      </div>
    </form>
  </dialog>;
}
