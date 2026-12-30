"use client";

import { useState, type ReactNode } from "react";
import { useTranslations } from "next-intl";
import { Wallet } from "lucide-react";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardFooter, CardHeader, CardTitle } from "@/components/ui/card";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Skeleton } from "@/components/ui/skeleton";
import { DataTable } from "@/components/data-table/data-table";
import { MoneyCell } from "@/components/business/money-cell";
import type { ColumnDef } from "@tanstack/react-table";
import {
  budgetErrorCode,
  HISTORY_SIZE,
  useBillingAccount,
  usePurchasablePlans,
  usePurchasePlan,
} from "@/lib/api/budget";
import type { BillingAccount, BillingPlan, FundingSource, PurchaseInput } from "@/lib/types/budget";
import { BudgetDate, QuotaAmount, QuotaMeasure, QuotaPeriodLabel } from "./quota-editor";
import { billingOperationId } from "./operation-id";
import { FundingSourceLogMenu } from "./funding-source-logs";
import { useAuth } from "@/lib/auth";

export function AccountPanel({
  account,
  history,
  userId,
}: {
  account: BillingAccount;
  history?: ReactNode;
  userId?: number;
}) {
  const t = useTranslations("budget");
  return (
    <div className="flex flex-col gap-6">
      <section
        aria-label={t("wallet")}
        className="flex flex-wrap items-center justify-between gap-4 rounded-lg border bg-card px-4 py-3"
      >
        <div className="flex items-center gap-2">
          <Wallet className="size-4 text-muted-foreground" />
          <h2 className="font-medium">{t("wallet")}</h2>
        </div>
        <div className="flex flex-wrap items-baseline gap-2">
          <span className="text-sm text-muted-foreground">{t("balance")}</span>
          <strong className="text-xl tabular-nums">
            <QuotaAmount metric="billed_cost" value={account.quota} />
          </strong>
        </div>
        <FundingSourceLogMenu fundingSourceId={account.wallet_funding_source_id ?? 0} userId={userId} />
      </section>
      <section className="flex flex-col gap-3" aria-label={t("myPlans")}>
        <h2 className="font-semibold">{t("myPlans")}</h2>
        {!account.subscriptions.length && (
          <p className="rounded-lg border p-4 text-sm text-muted-foreground">{t("noSubscriptions")}</p>
        )}
        {account.subscriptions.map((item) => (
          <article key={item.id} className="flex min-w-0 flex-col gap-3 rounded-lg border bg-card p-4">
            <header className="flex flex-wrap items-start justify-between gap-2">
              <div className="flex min-w-0 flex-wrap items-center gap-2">
                <h3 className="break-all font-semibold">{item.name}</h3>
                <Badge variant="secondary">{t(item.grant_method)}</Badge>
                <span className="text-xs text-muted-foreground">#{item.id}</span>
              </div>
              <div className="flex flex-wrap items-center gap-2">
                <span className="text-sm text-muted-foreground">
                  {t("expires")}: <BudgetDate seconds={item.expires_at} />
                </span>
                <FundingSourceLogMenu fundingSourceId={item.id} userId={userId} />
              </div>
            </header>
            <div className="grid gap-3 sm:grid-cols-2 2xl:grid-cols-3">
              {item.quotas.map((q) => (
                <div className="min-w-0 rounded-md border p-3" key={q.id}>
                  <QuotaMeasure
                    metric={q.metric}
                    used={q.used}
                    limit={q.limit}
                    resetAt={q.reset_at}
                    period={q.period}
                    showExhausted
                  />
                </div>
              ))}
            </div>
          </article>
        ))}
      </section>
      {history ?? <PackageHistory account={account} userId={userId} />}
    </div>
  );
}

function PackageHistory({
  account,
  page = 1,
  pageSize = HISTORY_SIZE,
  onPaginationChange,
  loading,
  action,
  userId,
}: {
  account?: BillingAccount;
  page?: number;
  pageSize?: number;
  onPaginationChange?: (page: number, pageSize: number) => void;
  loading?: boolean;
  action?: ReactNode;
  userId?: number;
}) {
  const t = useTranslations("budget");
  const columns: ColumnDef<FundingSource>[] = [
    { accessorKey: "starts_at", header: t("historyOpenedAt"), cell: ({ row }) => <BudgetDate seconds={row.original.starts_at} /> },
    { accessorKey: "name", header: t("historyPackage"), cell: ({ row }) => <span className="block max-w-48 truncate" title={row.original.name}>{row.original.name}</span> },
    { accessorKey: "grant_method", header: t("historyMethod"), cell: ({ row }) => <Badge variant="outline">{t(row.original.grant_method)}</Badge> },
    { accessorKey: "paid_amount", header: t("historyPaid"), cell: ({ row }) => <MoneyCell className="tabular-nums" quota={row.original.paid_amount} /> },
    { accessorKey: "expires_at", header: t("historyExpiresAt"), cell: ({ row }) => <BudgetDate seconds={row.original.expires_at} /> },
    { id: "logs", header: "", cell: ({ row }) => <FundingSourceLogMenu fundingSourceId={row.original.id} userId={userId} /> },
  ];
  const total = account?.history_total;
  return (
    <section className="flex min-w-0 flex-col gap-3" aria-label={t("history")}>
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="font-semibold">{t("history")}</h2>
        {action}
      </div>
      <DataTable
        columns={columns} data={account?.history ?? []} loading={loading}
        total={total} page={page} pageSize={pageSize}
        pageCount={Math.max(page, Math.ceil((total ?? 0) / pageSize))}
        onPaginationChange={onPaginationChange} paginationDisabled={loading}
        getRowId={(row) => String(row.id)}
      />
    </section>
  );
}

export function BillingHistoryView({ action }: { action?: ReactNode }) {
  const t = useTranslations("budget");
  const { user, isAdmin } = useAuth();
  const [pagination, setPagination] = useState({ page: 1, pageSize: HISTORY_SIZE });
  const account = useBillingAccount(pagination.page, pagination.pageSize);
  return (
    <div className="flex min-w-0 flex-col gap-3">
      {account.isError && <Alert variant="destructive"><AlertDescription>{t("loadError")}</AlertDescription></Alert>}
      <PackageHistory
        account={account.data} {...pagination} action={action} loading={account.isPending} userId={isAdmin ? user?.user_id : undefined}
        onPaginationChange={(page, pageSize) => setPagination({ page, pageSize })}
      />
    </div>
  );
}

export function PlanShop({
  plans,
  balance,
  purchase,
  onPriceChanged,
}: {
  plans: BillingPlan[];
  balance: number;
  purchase: (input: PurchaseInput) => Promise<unknown>;
  onPriceChanged?: () => Promise<unknown>;
}) {
  const t = useTranslations("budget");
  const [selected, setSelected] = useState<{ plan: BillingPlan; operation_id: string } | null>(null);
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [success, setSuccess] = useState(false);
  const priceChanged = error === "priceChanged";
  const current = selected && plans.find((p) => p.id === selected.plan.id);
  async function confirm() {
    if (!selected || pending || priceChanged) return;
    setPending(true);
    setError(null);
    try {
      await purchase({
        planId: selected.plan.id,
        operation_id: selected.operation_id,
        expected_price: selected.plan.price,
      });
      setSelected(null);
      setSuccess(true);
    } catch (e) {
      switch (budgetErrorCode(e)) {
        case "plan_price_changed":
          setError("priceChanged");
          await onPriceChanged?.();
          break;
        case "plan_unavailable":
          setError("planUnavailable");
          break;
        case "insufficient_quota":
          setError("notEnough");
          break;
        default:
          setError("purchaseError");
      }
    } finally {
      setPending(false);
    }
  }
  function choose(plan: BillingPlan) {
    setError(null);
    setSuccess(false);
    setSelected({ plan, operation_id: billingOperationId() });
  }
  return (
    <section className="flex flex-col gap-4" aria-label={t("shop")}>
      <div className="flex flex-wrap items-baseline justify-between gap-2 rounded-lg border bg-card px-4 py-3">
        <span className="text-sm font-medium">{t("balance")}</span>
        <strong className="text-lg">
          <QuotaAmount metric="billed_cost" value={balance} />
        </strong>
      </div>
      {success && (
        <Alert role="status">
          <AlertDescription>{t("purchased")}</AlertDescription>
        </Alert>
      )}
      {!plans.length && <p className="rounded-lg border p-4 text-sm text-muted-foreground">{t("noPlans")}</p>}
      <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-3">
        {plans.map((plan) => (
          <Card className="gap-3 py-4" key={plan.id}>
            <CardHeader className="gap-2 px-4">
              <CardTitle className="break-all">{plan.name}</CardTitle>
              {plan.description && <CardDescription className="break-words">{plan.description}</CardDescription>}
              <div className="flex flex-wrap items-baseline gap-2">
                <strong className="text-lg">
                  <QuotaAmount metric="billed_cost" value={plan.price} />
                </strong>
                <span className="text-sm text-muted-foreground">{t("days", { days: plan.duration_days })}</span>
              </div>
            </CardHeader>
            <CardContent className="flex flex-1 flex-col gap-2 border-t px-4 pt-3 text-sm">
              {plan.quotas.map((rule, i) => (
                <div className="flex flex-wrap justify-between gap-2" key={i}>
                  <span>
                    {t(`metric.${rule.metric}`)}{" "}
                    <span className="text-muted-foreground">
                      <QuotaPeriodLabel period={rule.period} />
                    </span>
                  </span>
                  <strong>
                    <QuotaAmount metric={rule.metric} value={rule.limit} />
                  </strong>
                </div>
              ))}
            </CardContent>
            <CardFooter className="flex flex-col items-stretch gap-2 px-4">
              {plan.price > 0 && balance < plan.price && (
                <p className="text-sm text-muted-foreground">{t("errors.notEnough")}</p>
              )}
              <Button className="w-full" disabled={plan.price > 0 && balance < plan.price} onClick={() => choose(plan)}>
                {t("buy")}
              </Button>
            </CardFooter>
          </Card>
        ))}
      </div>
      <Dialog
        open={!!selected}
        onOpenChange={(open) => {
          if (!open && !pending) setSelected(null);
        }}
      >
        {selected && (
          <DialogContent>
            <DialogHeader>
              <DialogTitle>{t("confirmTitle", { name: selected.plan.name })}</DialogTitle>
              <DialogDescription>{t("activationNotice")}</DialogDescription>
            </DialogHeader>
            <dl className="grid grid-cols-[1fr_auto] gap-x-4 gap-y-2 text-sm">
              <dt>{t("duration")}</dt>
              <dd>{t("days", { days: selected.plan.duration_days })}</dd>
              <dt>{t("balance")}</dt>
              <dd>
                <QuotaAmount metric="billed_cost" value={balance} />
              </dd>
              <dt>{t("purchaseCost")}</dt>
              <dd>
                <QuotaAmount metric="billed_cost" value={selected.plan.price} />
              </dd>
              <dt className="font-medium">{t("balanceAfter")}</dt>
              <dd className="font-medium">
                <QuotaAmount metric="billed_cost" value={balance - selected.plan.price} />
              </dd>
            </dl>
            {error && (
              <Alert variant="destructive">
                <AlertDescription>{t(`errors.${error}`)}</AlertDescription>
              </Alert>
            )}
            <DialogFooter>
              <Button variant="outline" disabled={pending} onClick={() => setSelected(null)}>
                {t("cancel")}
              </Button>
              {priceChanged ? (
                <Button
                  disabled={!current || current.price === selected.plan.price || pending}
                  onClick={() => current && choose(current)}
                >
                  {t("reviewPrice")}
                </Button>
              ) : (
                <Button disabled={pending || error === "planUnavailable"} onClick={confirm}>
                  {t("confirmBuy")}
                </Button>
              )}
            </DialogFooter>
          </DialogContent>
        )}
      </Dialog>
    </section>
  );
}

export function BillingAccountView() {
  const t = useTranslations("budget");
  const { user, isAdmin } = useAuth();
  const account = useBillingAccount();
  if (account.isError)
    return (
      <Alert variant="destructive">
        <AlertDescription>{t("loadError")}</AlertDescription>
      </Alert>
    );
  return account.data ? (
    <AccountPanel account={account.data} history={<BillingHistoryView />} userId={isAdmin ? user?.user_id : undefined} />
  ) : (
    <Skeleton className="h-24" />
  );
}
export function BillingShopView() {
  const t = useTranslations("budget");
  const plans = usePurchasablePlans();
  const account = useBillingAccount();
  const purchase = usePurchasePlan();
  if (plans.isError || account.isError)
    return (
      <Alert variant="destructive">
        <AlertDescription>{t("loadError")}</AlertDescription>
      </Alert>
    );
  return plans.data && account.data ? (
    <PlanShop
      plans={plans.data}
      balance={account.data.quota}
      purchase={purchase.mutateAsync}
      onPriceChanged={plans.refetch}
    />
  ) : (
    <Skeleton className="h-24" />
  );
}
