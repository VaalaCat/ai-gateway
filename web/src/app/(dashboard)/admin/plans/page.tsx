"use client";
import { useState } from "react";
import { useTranslations } from "next-intl";
import { Ellipsis, Plus } from "lucide-react";
import type { ColumnDef } from "@tanstack/react-table";
import { toast } from "sonner";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { PageLayout } from "@/components/layout/page-layout";
import { DataTable } from "@/components/data-table/data-table";
import { DataTableColumnHeader } from "@/components/data-table/column-header";
import { ColumnVisibility } from "@/components/data-table/column-visibility";
import { FilterableToolbar } from "@/components/data-table/filterable-toolbar";
import type { FilterValues } from "@/components/data-table/filter-spec";
import { DropdownMenu, DropdownMenuContent, DropdownMenuGroup, DropdownMenuItem, DropdownMenuTrigger } from "@/components/ui/dropdown-menu";
import { Switch } from "@/components/ui/switch";
import { PlanEditor } from "@/components/billing/plan-editor";
import { QuotaAmount, QuotaPeriodLabel } from "@/components/billing/quota-editor";
import { useAdminPlans, useSetPlanPurchasable } from "@/lib/api/budget";
import { useAuth } from "@/lib/auth";
import type { BillingPlan } from "@/lib/types/budget";

export default function PlansPage() {
  const t = useTranslations("budget");
  const tc = useTranslations("common");
  const { isAdmin, loading } = useAuth();
  const plans = useAdminPlans();
  const toggle = useSetPlanPurchasable();
  const [editing, setEditing] = useState<BillingPlan | "new" | null>(null);
  const [filters, setFilters] = useState<FilterValues>({});
  const [pagination, setPagination] = useState({ page: 1, pageSize: 10 });
  const search = String(filters.search ?? "").trim().toLocaleLowerCase();
  const rows = (isAdmin ? plans.data ?? [] : []).filter((plan) =>
    (!search || [plan.name, plan.description].some((text) => text.toLocaleLowerCase().includes(search))) &&
    (!filters.availability || plan.purchasable === (filters.availability === "available")),
  );
  const pageCount = Math.max(1, Math.ceil(rows.length / pagination.pageSize));
  const page = Math.min(pagination.page, pageCount);
  const columns: ColumnDef<BillingPlan>[] = [
    {
      accessorKey: "id",
      header: ({ column }) => <DataTableColumnHeader column={column} title={tc("id")} />,
      meta: { visibilityLabel: tc("id") },
    },
    {
      accessorKey: "name",
      header: ({ column }) => <DataTableColumnHeader column={column} title={t("planName")} />,
      enableHiding: false,
      cell: ({ row }) => (
        <div className="max-w-64">
          <strong className="block break-words">{row.original.name}</strong>
          {row.original.description && (
            <span className="block truncate text-xs text-muted-foreground">{row.original.description}</span>
          )}
        </div>
      ),
    },
    {
      accessorKey: "price",
      header: ({ column }) => <DataTableColumnHeader column={column} title={t("price")} />,
      meta: { visibilityLabel: t("price") },
      cell: ({ row }) => <QuotaAmount metric="billed_cost" value={row.original.price} />,
    },
    {
      accessorKey: "duration_days",
      header: ({ column }) => <DataTableColumnHeader column={column} title={t("duration")} />,
      meta: { visibilityLabel: t("duration") },
      cell: ({ row }) => t("days", { days: row.original.duration_days }),
    },
    {
      accessorKey: "priority",
      header: ({ column }) => <DataTableColumnHeader column={column} title={t("priority")} />,
      meta: { visibilityLabel: t("priority") },
    },
    {
      accessorKey: "purchasable",
      header: ({ column }) => <DataTableColumnHeader column={column} title={t("allowPurchase")} />,
      meta: { visibilityLabel: t("allowPurchase") },
      cell: ({ row: { original } }) => (
        <div className="flex items-center gap-2">
          <Switch
            aria-label={t("togglePurchase", { name: original.name })}
            checked={original.purchasable}
            disabled={toggle.isPending || plans.isFetching}
            onCheckedChange={(purchasable) => toggle.mutate(
              { id: original.id, purchasable },
              { onError: () => toast.error(t("saveError")) },
            )}
          />
          <Badge variant="outline">{t(original.purchasable ? "available" : "grantOnly")}</Badge>
        </div>
      ),
    },
    {
      id: "actions",
      header: tc("actions"),
      enableHiding: false,
      cell: ({ row }) => (
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button size="icon-sm" variant="ghost" aria-label={tc("actions")}><Ellipsis /></Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end">
            <DropdownMenuGroup>
              <DropdownMenuItem onSelect={() => row.toggleExpanded()}>{t("quotaRules")}</DropdownMenuItem>
              <DropdownMenuItem onSelect={() => setEditing(row.original)}>{t("editPlan")}</DropdownMenuItem>
            </DropdownMenuGroup>
          </DropdownMenuContent>
        </DropdownMenu>
      ),
    },
  ];
  return (
    <PageLayout
      title={t("planAdmin")}
      description={t("planAdminDescription")}
      maxWidth="full"
    >
      {isAdmin ? (
        <div className="flex flex-col gap-3">
          {plans.isError && (
            <Alert variant="destructive">
              <AlertDescription>{t("loadError")}</AlertDescription>
            </Alert>
          )}
          <DataTable
            columns={columns}
            data={rows}
            loading={plans.isPending}
            total={rows.length}
            page={page}
            pageCount={pageCount}
            pageSize={pagination.pageSize}
            paginateLocally
            onPaginationChange={(page, pageSize) => setPagination({ page, pageSize })}
            storageKey="billing-plans"
            toolbar={(table) => (
              <FilterableToolbar
                firstFilterFullWidthOnMobile
                spec={{
                  search: { kind: "text", placeholder: t("searchPlans") },
                  availability: {
                    kind: "enum",
                    placeholder: t("allowPurchase"),
                    options: [
                      { value: "available", label: t("available") },
                      { value: "grantOnly", label: t("grantOnly") },
                    ],
                  },
                }}
                value={filters}
                onChange={(patch) => {
                  setFilters((current) => ({ ...current, ...patch }));
                  setPagination((current) => ({ ...current, page: 1 }));
                }}
                secondaryContent={<ColumnVisibility table={table} />}
                primaryAction={<Button size="sm" onClick={() => setEditing("new")}>
                  <Plus data-icon="inline-start" />{t("newPlan")}
                </Button>}
              />
            )}
            getRowId={(row) => String(row.id)}
            expandedRowWidth="viewport"
            renderExpandedRow={({ original }) => (
              <div className="grid gap-2 sm:grid-cols-2">
                {original.quotas.map((rule, index) => (
                  <div className="flex flex-wrap justify-between gap-2 rounded-md border bg-card p-3" key={index}>
                    <span>
                      {t(`metric.${rule.metric}`)} · <QuotaPeriodLabel period={rule.period} />
                    </span>
                    <strong>
                      <QuotaAmount metric={rule.metric} value={rule.limit} />
                    </strong>
                  </div>
                ))}
              </div>
            )}
          />
          {editing && <PlanEditor plan={editing === "new" ? undefined : editing} onClose={() => setEditing(null)} />}
        </div>
      ) : (
        !loading && (
          <Alert variant="destructive">
            <AlertDescription>{t("restricted")}</AlertDescription>
          </Alert>
        )
      )}
    </PageLayout>
  );
}
