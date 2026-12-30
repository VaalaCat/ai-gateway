"use client";
import { useId, useState } from "react";
import { useTranslations } from "next-intl";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Field, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Skeleton } from "@/components/ui/skeleton";
import { useAdminPlans, useFundingSourceOptions, useFundingSources, useGrantPlan, useUpdateFundingSource } from "@/lib/api/budget";
import { useUpdateQuota } from "@/lib/api/users";
import type { User } from "@/lib/types";
import type { FundingSource } from "@/lib/types/budget";
import { BudgetDate, BudgetSelect, QuotaAmount, QuotaEditor } from "./quota-editor";
import { parseQuotaAmount } from "./quota-period";
import { billingOperationId } from "./operation-id";
import { FundingSourceLogMenu } from "./funding-source-logs";

export function UserBillingAccount({ user }: { user: User }) {
  const t = useTranslations("budget");
  const id = useId();
  const wallet = useUpdateQuota();
  const fundingOptions = useFundingSourceOptions(user.id);
  const walletId = fundingOptions.data?.find((source) => source.is_wallet)?.id ?? 0;
  const [adjust, setAdjust] = useState(false);
  const [delta, setDelta] = useState("");
  const amount = parseQuotaAmount(delta, true, true);
  return (
    <div className="flex min-w-0 flex-col gap-3">
      <section className="flex flex-col gap-3 rounded-md border bg-card p-3">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h3 className="font-semibold">
            {t("wallet")}: <QuotaAmount metric="billed_cost" value={user.quota} />
          </h3>
          <div className="flex flex-wrap gap-2">
          <FundingSourceLogMenu fundingSourceId={walletId} userId={user.id} />
          <Button
            variant="outline"
            size="sm"
            aria-expanded={adjust}
            onClick={() => {
              wallet.reset();
              setAdjust(!adjust);
            }}
          >
            {t("adjustWallet")}
          </Button>
          </div>
        </div>
        {adjust && (
          <div className="flex flex-wrap items-end gap-2">
            <Field className="max-w-56">
              <FieldLabel htmlFor={`${id}-delta`}>{t("walletDelta")}</FieldLabel>
              <Input id={`${id}-delta`} inputMode="decimal" value={delta} onChange={(e) => setDelta(e.target.value)} />
            </Field>
            <Button
              size="sm"
              disabled={!amount || wallet.isPending}
              onClick={() =>
                amount &&
                wallet.mutate(
                  { id: user.id, delta: amount },
                  {
                    onSuccess: () => {
                      setDelta("");
                      setAdjust(false);
                    },
                  },
                )
              }
            >
              {t("save")}
            </Button>
          </div>
        )}
        {wallet.isError && (
          <Alert variant="destructive">
            <AlertDescription>{t("saveError")}</AlertDescription>
          </Alert>
        )}
      </section>
      <FundingSources userId={user.id} />
      <QuotaEditor ownerType="user" ownerId={user.id} />
    </div>
  );
}
function FundingSources({ userId }: { userId: number }) {
  const t = useTranslations("budget");
  const id = useId();
  const sources = useFundingSources(userId);
  const [grantOpen, setGrantOpen] = useState(false);
  const [selected, setSelected] = useState<{ id: string; operation: string } | null>(null);
  const [expanded, setExpanded] = useState<number | null>(null);
  const templates = useAdminPlans(grantOpen);
  const grant = useGrantPlan();
  return (
    <section className="flex min-w-0 flex-col gap-3 rounded-md border bg-card p-3">
      <div className="flex flex-wrap justify-between gap-2">
        <h3 className="font-semibold">{t("packageInstances")}</h3>
        <Button
          size="sm"
          variant="outline"
          onClick={() => {
            setGrantOpen(!grantOpen);
            setSelected(null);
            grant.reset();
          }}
        >
          {t("grantPlan")}
        </Button>
      </div>
      {grantOpen && (
        <div className="flex flex-wrap items-end gap-2">
          <Field className="max-w-72">
            <FieldLabel htmlFor={`${id}-plan`}>{t("selectPlan")}</FieldLabel>
            <BudgetSelect
              id={`${id}-plan`}
              value={selected?.id ?? ""}
              options={(templates.data ?? []).map((plan) => ({ value: String(plan.id), label: plan.name }))}
              onChange={(value) => {
                grant.reset();
                setSelected({ id: value, operation: billingOperationId() });
              }}
            />
          </Field>
          <Button
            size="sm"
            disabled={!selected || grant.isPending}
            onClick={() =>
              selected &&
              grant.mutate(
                { userId, plan_id: Number(selected.id), operation_id: selected.operation },
                {
                  onSuccess: () => {
                    setGrantOpen(false);
                    setSelected(null);
                  },
                },
              )
            }
          >
            {t("grantPlan")}
          </Button>
          {templates.isSuccess && !templates.data.length && (
            <p className="text-sm text-muted-foreground">{t("noTemplates")}</p>
          )}
        </div>
      )}
      {(sources.isError || templates.isError || grant.isError) && (
        <Alert variant="destructive">
          <AlertDescription>{t(grant.isError ? "saveError" : "loadError")}</AlertDescription>
        </Alert>
      )}
      {sources.isPending && <Skeleton className="h-8" />}
      {sources.data?.length === 0 && <p className="text-sm text-muted-foreground">{t("noInstances")}</p>}
      {sources.data?.map((source) => (
        <SourceRow
          key={source.id}
          source={source}
          expanded={expanded === source.id}
          toggle={() => setExpanded(expanded === source.id ? null : source.id)}
        />
      ))}
    </section>
  );
}
function localInputDate(seconds: number) {
  if (!seconds) return "";
  const date = new Date(seconds * 1000);
  return new Date(date.valueOf() - date.getTimezoneOffset() * 60000).toISOString().slice(0, 16);
}
function SourceRow({ source, expanded, toggle }: { source: FundingSource; expanded: boolean; toggle: () => void }) {
  const t = useTranslations("budget");
  const [now, setNow] = useState(() => Math.floor(Date.now() / 1000));
  const [mode, setMode] = useState<"expiry" | "priority" | "end" | null>(null);
  const [value, setValue] = useState("");
  const update = useUpdateFundingSource();
  const expires_at = value ? Math.floor(new Date(value).valueOf() / 1000) : 0;
  const priority = parseQuotaAmount(value, false, true);
  function toggleMode(next: typeof mode, initial = "") {
    update.reset();
    setMode(mode === next ? null : next);
    setValue(initial);
  }
  function finishEdit() {
    setMode(null);
    setNow(Math.floor(Date.now() / 1000));
  }
  const expired = source.expires_at > 0 && source.expires_at <= now;
  return (
    <article aria-label={source.name} className="flex flex-col gap-3 rounded-md border p-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-wrap items-center gap-2">
          <strong className="break-all">{source.name}</strong>
          <Badge variant="outline">{t(source.grant_method)}</Badge>
          {expired && <Badge variant="secondary">{t("expired")}</Badge>}
          <span className="text-sm text-muted-foreground">
            {t("expires")}: <BudgetDate seconds={source.expires_at} />
          </span>
          <span className="text-sm text-muted-foreground">
            {t("priority")}: {source.priority}
          </span>
        </div>
        <div className="flex flex-wrap gap-1">
          <FundingSourceLogMenu fundingSourceId={source.id} userId={source.user_id} />
          <Button variant="ghost" size="sm" onClick={() => toggleMode("expiry", localInputDate(source.expires_at))}>
            {t("changeExpiry")}
          </Button>
          <Button variant="ghost" size="sm" onClick={() => toggleMode("priority", String(source.priority))}>
            {t("changePriority")}
          </Button>
          {!expired && (
            <Button variant="ghost" size="sm" onClick={() => toggleMode("end")}>
              {t("endPackage")}
            </Button>
          )}
          <Button variant="ghost" size="sm" aria-expanded={expanded} onClick={toggle}>
            {t("manageQuotas")}
          </Button>
        </div>
      </div>
      {mode === "expiry" && (
        <div className="flex flex-wrap items-end gap-2">
          <Field className="max-w-64">
            <FieldLabel htmlFor={`expiry-${source.id}`}>{t("expiryAt")}</FieldLabel>
            <Input
              id={`expiry-${source.id}`}
              type="datetime-local"
              value={value}
              onChange={(e) => setValue(e.target.value)}
            />
          </Field>
          <Button
            size="sm"
            disabled={
              !Number.isSafeInteger(expires_at) ||
              (expires_at !== 0 && expires_at < source.starts_at) ||
              update.isPending
            }
            onClick={() => update.mutate({ id: source.id, expires_at }, { onSuccess: finishEdit })}
          >
            {t("save")}
          </Button>
          <p className="w-full text-xs text-muted-foreground">{t("expiryNote")}</p>
        </div>
      )}
      {mode === "priority" && (
        <div className="flex flex-wrap items-end gap-2">
          <Field className="max-w-48">
            <FieldLabel htmlFor={`priority-${source.id}`}>{t("priority")}</FieldLabel>
            <Input
              id={`priority-${source.id}`}
              type="number"
              value={value}
              onChange={(e) => setValue(e.target.value)}
            />
          </Field>
          <Button
            size="sm"
            disabled={priority === null || update.isPending}
            onClick={() => priority !== null && update.mutate({ id: source.id, priority }, { onSuccess: finishEdit })}
          >
            {t("save")}
          </Button>
        </div>
      )}
      {mode === "end" && (
        <div className="flex flex-wrap items-center gap-2">
          <p className="flex-1 text-sm">{t("endPackageConfirm")}</p>
          <Button size="sm" variant="ghost" onClick={() => setMode(null)}>
            {t("cancel")}
          </Button>
          <Button
            size="sm"
            variant="destructive"
            disabled={update.isPending}
            onClick={() => update.mutate({ id: source.id, end: true }, { onSuccess: finishEdit })}
          >
            {t("endPackage")}
          </Button>
        </div>
      )}
      {update.isError && (
        <Alert variant="destructive">
          <AlertDescription>{t("saveError")}</AlertDescription>
        </Alert>
      )}
      {expanded && (
        <QuotaEditor ownerType="funding_source" ownerId={source.id} canAdd={!expired && source.starts_at <= now} />
      )}
    </article>
  );
}
