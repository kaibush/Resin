import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import type { ColumnDef } from "@tanstack/react-table";
import { AlertTriangle, Pencil, RefreshCw, Search } from "lucide-react";
import { useState } from "react";
import { Badge } from "../../components/ui/Badge";
import { Button } from "../../components/ui/Button";
import { Card } from "../../components/ui/Card";
import { DataTable } from "../../components/ui/DataTable";
import { Input } from "../../components/ui/Input";
import { OffsetPagination } from "../../components/ui/OffsetPagination";
import { Select } from "../../components/ui/Select";
import { useI18n } from "../../i18n";
import { formatApiErrorMessage } from "../../lib/error-message";
import { listPlatformIPHistory, releasePlatformIPLeases, resetPlatformIPHistory, updatePlatformIPHistory } from "./api";
import { PlatformIPHistoryDialog, type IPHistoryAction, type IPHistorySubmission } from "./PlatformIPHistoryDialog";
import type { ListIPHistoryInput, Platform, PlatformIPHistory } from "./types";

const PAGE_SIZES = [25, 50, 100] as const;

export function PlatformIPHistoryPanel({ platform, onConfigure }: { platform: Platform; onConfigure: () => void }) {
  const { t } = useI18n();
  const client = useQueryClient();
  const [page, setPage] = useState(0);
  const [pageSize, setPageSize] = useState<number>(25);
  const [search, setSearch] = useState("");
  const [submittedSearch, setSubmittedSearch] = useState("");
  const [status, setStatus] = useState<ListIPHistoryInput["status"]>("");
  const [order, setOrder] = useState<"asc" | "desc">("desc");
  const query = useQuery({
    queryKey: ["platform-ip-history", platform.id, page, pageSize, submittedSearch, status, order, platform.updated_at],
    queryFn: () => listPlatformIPHistory(platform.id, {
      limit: pageSize, offset: page * pageSize, egress_ip: submittedSearch,
      status, sort_by: "historical_accounts", sort_order: order,
    }),
    refetchInterval: 30_000,
    refetchIntervalInBackground: false,
  });
  const [action, setAction] = useState<IPHistoryAction | null>(null);
  const [selected, setSelected] = useState(() => new Map<string, PlatformIPHistory>());
  const update = useMutation({
    mutationFn: async (submission: IPHistorySubmission) => {
      switch (submission.kind) {
        case "edit":
          return { ...await updatePlatformIPHistory(platform.id, submission.items), history_reset: false };
        case "release":
          return { ...await releasePlatformIPLeases(platform.id, submission.ips, submission.resetHistory), updated_ips: 0 };
        case "reset":
          await resetPlatformIPHistory(platform.id, submission.ip);
          return { updated_ips: 0, released_leases: 0, affected_accounts: 0, history_reset: true };
      }
    },
    onSuccess: async (_, submission) => {
      setAction(null);
      const ips = submission.kind === "edit" ? submission.items.map((item) => item.egress_ip)
        : submission.kind === "release" ? submission.ips : [submission.ip];
      setSelected((previous) => {
        const next = new Map(previous);
        ips.forEach((ip) => next.delete(ip));
        return next;
      });
      const keys = submission.kind === "reset" ? ["platform-ip-history"] : ["platform-ip-history", "platform-leases", "platform-monitor"];
      await Promise.all(keys.map((key) => client.invalidateQueries({ queryKey: [key] })));
    },
  });
  const pageRows = query.data?.items ?? [];
  const selectedOnPage = pageRows.filter((row) => selected.has(row.egress_ip)).length;
  function toggleRows(rows: PlatformIPHistory[], checked: boolean) {
    setSelected((previous) => {
      const next = new Map(previous);
      for (const row of rows) {
        if (checked) next.set(row.egress_ip, row);
        else next.delete(row.egress_ip);
      }
      return next;
    });
  }
  function openAction(kind: IPHistoryAction["kind"], rows?: PlatformIPHistory[]) {
    update.reset();
    const latest = new Map(pageRows.map((row) => [row.egress_ip, row]));
    setAction({ kind, rows: rows ?? Array.from(selected, ([ip, row]) => latest.get(ip) ?? row) });
  }
  const summary = query.data?.summary;
  const columns: ColumnDef<PlatformIPHistory>[] = [
    {
      id: "select", meta: { label: t("选择") },
      header: () => <input type="checkbox" aria-label={t("选择本页全部 IP")}
        checked={pageRows.length > 0 && selectedOnPage === pageRows.length}
        ref={(el) => { if (el) el.indeterminate = selectedOnPage > 0 && selectedOnPage < pageRows.length; }}
        onChange={(e) => toggleRows(pageRows, e.target.checked)} />,
      cell: ({ row: { original } }) => <input type="checkbox" aria-label={t("选择 {{ip}}", { ip: original.egress_ip })}
        checked={selected.has(original.egress_ip)} onChange={(e) => toggleRows([original], e.target.checked)} />,
    },
    { accessorKey: "egress_ip", header: t("出口 IP") },
    { accessorKey: "historical_accounts", header: t("历史不同账号数"), cell: ({ row: { original } }) => <>
      <Button size="sm" variant="ghost" disabled={update.isPending} onClick={() => openAction("edit", [original])}
        aria-label={t("修改 {{ip}} 的历史不同账号数", { ip: original.egress_ip })}>
        <strong>{original.historical_accounts.toLocaleString()}</strong><Pencil size={13} aria-hidden="true" />
      </Button>
      {original.recorded_accounts !== original.historical_accounts && <small className="muted">
        {t("实记 {{count}}", { count: original.recorded_accounts })}
      </small>}
    </> },
    { accessorKey: "active_accounts", header: t("当前活跃租约数") },
	{ accessorKey: "exposure_accounts", header: t("真实累计账号数") },
    { accessorKey: "node_count", header: t("可用节点数") },
    { id: "limit", header: t("软门限"), cell: () => summary?.enabled && summary.soft_limit > 0 ? summary.soft_limit : "—" },
    {
      accessorKey: "threshold_status", header: t("门限状态"),
      cell: ({ row }) => {
        const value = row.original.threshold_status;
        return <Badge variant={value === "reached" || value === "blocked" ? "warning" : value === "below" ? "success" : "muted"}>
          {t({ disabled: "未启用", unlimited: "未设门限", below: "低于门限", reached: "已达门限", blocked: "历史暴露超限" }[value])}
        </Badge>;
      },
    },
    {
      id: "actions", header: t("操作"),
      cell: ({ row: { original } }) => <div className="detail-actions">
        <Button variant="ghost" size="sm" disabled={update.isPending || (!original.historical_accounts && !original.recorded_accounts)}
          aria-label={t("清零 {{ip}} 的历史计数", { ip: original.egress_ip })}
          onClick={() => openAction("reset", [original])}>{t("清零历史")}</Button>
        <Button variant="secondary" size="sm" disabled={update.isPending || original.active_accounts === 0}
          aria-label={t("释放 {{ip}} 的租约并换 IP", { ip: original.egress_ip })}
          onClick={() => openAction("release", [original])}>{t("释放并换 IP")}</Button>
      </div>,
    },
  ];
  const total = query.data?.total ?? 0;
  const error = query.error;
  return <section className="platform-ip-history">
    <div className="platform-drawer-section-head platform-lease-head">
      <div>
        <h4>{t("出口 IP 使用历史")}</h4>
        <p>{t("展示当前平台全部可用出口 IP，包含历史计数为 0 的 IP；多个节点共用同一出口时合并展示。")}</p>
      </div>
      <Button variant="secondary" onClick={onConfigure}>{t("配置历史均衡")}</Button>
    </div>
    <div className="callout">
      <div>
        <Badge variant={platform.ip_governance_enabled ? "success" : "muted"}>{platform.ip_governance_enabled ? t("历史均衡已开启") : t("历史均衡已关闭")}</Badge>
        <p>{t("历史计数按出口 IP 去重粘性标记，跨平台合并。同一标记再次使用同一 IP 不增加，租约过期不减少。关闭开关后停止记录和历史均衡，已有历史保留。")}</p>
        <p>{t("软门限全部达到后仍会选择历史账号最少的 IP。历史从功能启用后累计，升级时仅补入仍保留的绑定，不能还原更早已丢失的记录。")}</p>
      </div>
    </div>
    <div className="platform-monitor-kpi-grid" aria-live="polite">
      {[
        ["当前池可用 IP", summary?.available_ips],
        ["已有历史的 IP", summary?.used_ips],
        ["历史计数为零的 IP", summary?.unused_ips],
        ["已达门限的 IP", summary?.reached_ips],
      ].map(([label, value]) => <Card className="platform-monitor-kpi-card" key={String(label)}>
        <div><p className="platform-monitor-kpi-label">{t(String(label))}</p>
          <p className="platform-monitor-kpi-value">{typeof value === "number" ? value.toLocaleString() : "—"}</p></div>
      </Card>)}
    </div>
    <p className="muted">{t("其中 {{count}} 个可用 IP 当前有活跃租约。", { count: summary?.active_ips ?? "—" })}</p>
	{summary?.exposure_protection && <p className="muted">{t("真实历史限制：每账号最多 {{account}} 个 IP，每 IP 最多 {{ip}} 个账号；{{blocked}} 个出口超限，停止分配。清零策略计数不会清除真实历史。", { account: summary.account_historical_ip_limit, ip: summary.ip_historical_account_limit, blocked: summary.blocked_ips })}</p>}
    <form className="platform-ip-history-toolbar" onSubmit={(event) => { event.preventDefault(); setSubmittedSearch(search.trim()); setPage(0); }}>
      <label className="search-box" htmlFor="ip-history-search"><Search size={16} />
        <Input id="ip-history-search" type="search" value={search} onChange={(event) => setSearch(event.target.value)} placeholder={t("搜索出口 IP")} aria-label={t("搜索出口 IP")} />
      </label>
      <Button variant="secondary" type="submit">{t("搜索")}</Button>
      <Select aria-label={t("筛选 IP 使用状态")} value={status} onChange={(event) => { setStatus(event.target.value as ListIPHistoryInput["status"]); setPage(0); }}>
        <option value="">{t("全部可用 IP")}</option><option value="unused">{t("历史计数为零")}</option><option value="reached">{t("已达门限")}</option>
      </Select>
      <Select aria-label={t("历史账号数排序")} value={order} onChange={(event) => { setOrder(event.target.value as "asc" | "desc"); setPage(0); }}>
        <option value="desc">{t("历史账号数：从多到少")}</option><option value="asc">{t("历史账号数：从少到多")}</option>
      </Select>
      <Button type="button" variant="secondary" size="sm" disabled={query.isFetching} onClick={() => void query.refetch()}>
        <RefreshCw size={16} className={query.isFetching ? "spin" : undefined} />{t("刷新")}
      </Button>
    </form>
    <div className="platform-ip-history-toolbar">
      <span aria-live="polite">{t("已选 {{count}} 个 IP", { count: selected.size })}</span>
      <Button variant="secondary" size="sm" disabled={!selected.size || update.isPending} onClick={() => openAction("edit")}>
        {t("批量修改历史不同账号数")}
      </Button>
      <Button variant="secondary" size="sm" disabled={!selected.size || update.isPending} onClick={() => openAction("release")}>
        {t("批量释放并换 IP")}
      </Button>
      {selected.size > 0 && <Button variant="ghost" size="sm" onClick={() => setSelected(new Map())}>{t("清除选择")}</Button>}
    </div>
    {error ? <div className="callout callout-error" role="alert"><AlertTriangle size={14} /><span>{formatApiErrorMessage(error, t)}</span></div> : null}
    {update.isSuccess && update.variables && <p role="status">
      {update.variables.kind === "edit" && t("已修改 {{ips}} 个出口的计数。", { ips: update.data.updated_ips })}
      {update.variables.kind !== "reset" && t("已释放 {{leases}} 条租约，涉及 {{accounts}} 个不同账号。", {
        leases: update.data.released_leases, accounts: update.data.affected_accounts,
      })}
      {update.data.history_reset && t("所选出口的历史记录已清零。")}
    </p>}
    {query.isPending ? <p className="muted">{t("正在加载 IP 使用历史...")}</p> : null}
    {query.data ? <>
      {query.data.items.length ? <DataTable data={query.data.items} columns={columns} getRowId={(row) => row.egress_ip} /> : <div className="empty-box">{t("没有匹配的可用出口 IP")}</div>}
      <OffsetPagination page={page} totalPages={Math.max(1, Math.ceil(total / pageSize))} totalItems={total} pageSize={pageSize}
        pageSizeOptions={PAGE_SIZES} disabled={query.isFetching} onPageChange={setPage} onPageSizeChange={(size) => { setPageSize(size); setPage(0); }} />
    </> : null}
    {action && <PlatformIPHistoryDialog action={action} pending={update.isPending} onClose={() => setAction(null)}
      error={update.isError ? formatApiErrorMessage(update.error, t) : undefined} onSave={(submission) => update.mutate(submission)} />}
  </section>;
}
