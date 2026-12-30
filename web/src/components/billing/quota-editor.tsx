"use client";

import { useId, useState } from "react";
import { useLocale, useTranslations } from "next-intl";
import { ChevronDown, Plus } from "lucide-react";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Field, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Progress } from "@/components/ui/progress";
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { TooltipProvider } from "@/components/ui/tooltip";
import { MoneyCell } from "@/components/business/money-cell";
import { useQuotaChange, useQuotas, useQuotaUsage } from "@/lib/api/budget";
import type { QuotaMetric, QuotaOwnerType, QuotaPeriod, QuotaRecord, QuotaSpec } from "@/lib/types/budget";
import { UNIT_QUOTA_SCALE } from "@/lib/utils/format";
import {
  calendarQuotaPeriod,
  isMoney,
  nextQuotaPeriod,
  parseQuotaAmount,
  quotaDraft,
  quotaMetrics,
  quotaPeriods,
  quotaSpec,
  recordQuota,
} from "./quota-period";

export function BudgetDate({ seconds, zone }: { seconds: number; zone?: string }) {
  const locale = useLocale();
  const t = useTranslations("budget");
  return seconds
    ? new Intl.DateTimeFormat(locale, { dateStyle: "medium", timeStyle: "short", timeZone: zone || undefined }).format(
        seconds * 1000,
      )
    : t("permanent");
}
export function QuotaAmount({ metric, value }: { metric: QuotaMetric; value: number }) {
  const locale = useLocale();
  return isMoney(metric) ? (
    <TooltipProvider>
      <MoneyCell quota={value} />
    </TooltipProvider>
  ) : (
    <span className="tabular-nums">{new Intl.NumberFormat(locale).format(value)}</span>
  );
}
export function QuotaPeriodLabel({ period }: { period: QuotaPeriod }) {
  const t = useTranslations("budget");
  const locale = useLocale();
  if (period.kind === "lifetime") return t("period.lifetime");
  if (period.kind === "interval") {
    const seconds = period.duration_seconds ?? 0;
    const parts = [
      [Math.floor(seconds / 3600), "hour"],
      [Math.floor(seconds / 60) % 60, "minute"],
      [seconds % 60, "second"],
    ] as const;
    const duration = new Intl.ListFormat(locale, { type: "unit", style: "short" }).format(
      parts
        .filter(([value]) => value > 0)
        .map(([value, unit]) =>
          new Intl.NumberFormat(locale, { style: "unit", unit, unitDisplay: "long" }).format(value),
        ),
    );
    return t("cycle.interval", { duration });
  }
  const { zone, origin, seconds, clock } = calendarQuotaPeriod(period);
  if (period.kind === "daily") return t("cycle.daily", { clock, zone });
  if (period.kind === "monthly") return t("cycle.monthly", { day: origin.day, clock, zone });
  const weekday = new Intl.DateTimeFormat(locale, { weekday: "long", timeZone: zone }).format(seconds * 1000);
  return t("cycle.weekly", { weekday, clock, zone });
}

export function QuotaMeasure({
  metric,
  used,
  limit,
  resetAt,
  period,
  showExhausted = false,
}: {
  metric: QuotaMetric;
  used: number;
  limit: number;
  resetAt: number;
  period: QuotaPeriod;
  showExhausted?: boolean;
}) {
  const t = useTranslations("budget");
  const zone =
    period.kind === "daily" || period.kind === "weekly" || period.kind === "monthly"
      ? calendarQuotaPeriod(period).zone
      : undefined;
  return (
    <div className="flex min-w-0 flex-col gap-2">
      <div className="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1">
        <span className="flex flex-wrap items-center gap-2">
          <span className="font-medium">{t(`metric.${metric}`)}</span>
          {showExhausted && used >= limit && <Badge variant="destructive">{t("exhausted")}</Badge>}
        </span>
        <span className="tabular-nums">
          <QuotaAmount metric={metric} value={used} /> / <QuotaAmount metric={metric} value={limit} />
        </span>
      </div>
      <span className="text-xs text-muted-foreground">
        <QuotaPeriodLabel period={period} />
      </span>
      <Progress
        value={limit === 0 ? 100 : Math.min(100, Math.max(0, (100 * used) / limit))}
        aria-label={t(`metric.${metric}`)}
      />
      <div className="flex flex-wrap justify-between gap-x-4 gap-y-1 text-xs text-muted-foreground">
        <span>
          {t("remaining")}: <QuotaAmount metric={metric} value={Math.max(0, limit - used)} />
        </span>
        <span>
          {t("reset")}:{" "}
          {resetAt ? (
            <>
              <BudgetDate seconds={resetAt} zone={zone} />
              {zone ? ` (${zone})` : null}
            </>
          ) : (
            t("noReset")
          )}
        </span>
      </div>
    </div>
  );
}

export function BudgetSelect({
  id,
  value,
  options,
  onChange,
}: {
  id: string;
  value: string;
  options: readonly { value: string; label: string }[];
  onChange: (v: string) => void;
}) {
  return (
    <Select value={value} onValueChange={onChange}>
      <SelectTrigger id={id} className="w-full">
        <SelectValue />
      </SelectTrigger>
      <SelectContent>
        <SelectGroup>
          {options.map((opt) => (
            <SelectItem key={opt.value} value={opt.value}>
              {opt.label}
            </SelectItem>
          ))}
        </SelectGroup>
      </SelectContent>
    </Select>
  );
}
const builtinZones = [
  "UTC",
  ...(Intl.supportedValuesOf?.("timeZone") ?? ["Asia/Shanghai", "America/New_York", "Europe/London"]),
];

function QuotaFields({
  spec,
  onSave,
  onCancel,
  relative,
  pending = false,
}: {
  spec?: QuotaSpec;
  onSave: (spec: QuotaSpec) => void;
  onCancel: () => void;
  relative: boolean;
  pending?: boolean;
}) {
  const id = useId();
  const locale = useLocale();
  const t = useTranslations("budget");
  const [draft, setDraft] = useState(() => quotaDraft(spec));
  const [now] = useState(() => Math.floor(Date.now() / 1000));
  const result = quotaSpec(draft, spec);
  const calendar = draft.kind !== "lifetime" && draft.kind !== "interval";
  const changed =
    !!spec &&
    !!result &&
    (spec.metric !== result.metric ||
      spec.period.kind !== result.period.kind ||
      (spec.period.duration_seconds ?? 0) !== (result.period.duration_seconds ?? 0) ||
      (spec.period.anchor ?? "").replace(/^0001-01-01.*$/, "") !== (result.period.anchor ?? ""));
  const preview = result && (!relative || calendar) ? nextQuotaPeriod(result.period, now).resetAt : 0;
  const limitLabel = t(isMoney(draft.metric) ? "limitUsd" : "limit");
  return (
    <div className="flex flex-col gap-3 rounded-md border bg-background p-3">
      <FieldGroup className="grid gap-3 sm:grid-cols-3">
        <Field>
          <FieldLabel htmlFor={`${id}-metric`}>{t("metricLabel")}</FieldLabel>
          <BudgetSelect
            id={`${id}-metric`}
            value={draft.metric}
            options={quotaMetrics.map((value) => ({ value, label: t(`metric.${value}`) }))}
            onChange={(value) => setDraft({ ...draft, metric: value as QuotaMetric })}
          />
        </Field>
        <Field>
          <FieldLabel htmlFor={`${id}-limit`}>{limitLabel}</FieldLabel>
          <Input
            id={`${id}-limit`}
            inputMode={isMoney(draft.metric) ? "decimal" : "numeric"}
            value={draft.limit}
            onChange={(e) => setDraft({ ...draft, limit: e.target.value })}
          />
        </Field>
        <Field>
          <FieldLabel htmlFor={`${id}-period`}>{t("periodLabel")}</FieldLabel>
          <BudgetSelect
            id={`${id}-period`}
            value={draft.kind}
            options={quotaPeriods.map((value) => ({ value, label: t(`period.${value}`) }))}
            onChange={(value) => setDraft({ ...draft, kind: value as QuotaPeriod["kind"] })}
          />
        </Field>
        {draft.kind === "interval" && (
          <Field>
            <FieldLabel htmlFor={`${id}-hours`}>{t("hours")}</FieldLabel>
            <Input
              inputMode="decimal"
              id={`${id}-hours`}
              value={draft.hours}
              onChange={(e) => setDraft({ ...draft, hours: e.target.value })}
            />
          </Field>
        )}
        {calendar && (
          <>
            <Field>
              <FieldLabel htmlFor={`${id}-zone`}>{t("timezone")}</FieldLabel>
              <BudgetSelect
                id={`${id}-zone`}
                value={draft.zone}
                options={[...new Set([...builtinZones, draft.zone])].map((value) => ({ value, label: value }))}
                onChange={(value) => setDraft({ ...draft, zone: value })}
              />
            </Field>
            <Field>
              <FieldLabel htmlFor={`${id}-clock`}>{t("resetTime")}</FieldLabel>
              <Input
                id={`${id}-clock`}
                type="time"
                value={draft.clock}
                onChange={(e) => setDraft({ ...draft, clock: e.target.value })}
              />
            </Field>
            {draft.kind === "monthly" && (
              <Field>
                <FieldLabel htmlFor={`${id}-day`}>{t("monthDay")}</FieldLabel>
                <Input
                  id={`${id}-day`}
                  type="number"
                  min={1}
                  max={31}
                  value={draft.day}
                  onChange={(e) => setDraft({ ...draft, day: e.target.value })}
                />
              </Field>
            )}
            {draft.kind === "weekly" && (
              <Field>
                <FieldLabel htmlFor={`${id}-weekday`}>{t("weekday")}</FieldLabel>
                <BudgetSelect
                  id={`${id}-weekday`}
                  value={draft.weekday}
                  options={Array.from({ length: 7 }, (_, i) => ({
                    value: String(i),
                    label: new Intl.DateTimeFormat(locale, { weekday: "long", timeZone: "UTC" }).format(
                      Date.UTC(2022, 0, 2 + i),
                    ),
                  }))}
                  onChange={(value) => setDraft({ ...draft, weekday: value })}
                />
              </Field>
            )}
          </>
        )}
      </FieldGroup>
      {draft.kind === "interval" && relative && <p className="text-xs text-muted-foreground">{t("fromActivation")}</p>}
      {preview > 0 && (
        <p className="text-xs text-muted-foreground">
          {t("resetPreview")}: <BudgetDate seconds={preview} zone={calendar ? draft.zone : undefined} />
        </p>
      )}
      {changed && (
        <Alert>
          <AlertDescription>{t("newCounter")}</AlertDescription>
        </Alert>
      )}
      <div className="flex flex-wrap justify-end gap-2">
        <Button type="button" variant="ghost" size="sm" onClick={onCancel}>
          {t("cancel")}
        </Button>
        <Button type="button" size="sm" disabled={!result || pending} onClick={() => result && onSave(result)}>
          {t("saveRule")}
        </Button>
      </div>
    </div>
  );
}

export function QuotaSpecList({
  rules,
  onChange,
  relative = true,
  onEditingChange,
}: {
  rules: readonly QuotaSpec[];
  onChange: (rules: QuotaSpec[]) => void;
  relative?: boolean;
  onEditingChange?: (editing: boolean) => void;
}) {
  const t = useTranslations("budget");
  const [editing, setEditing] = useState<number | null>(null);
  function edit(index: number | null) {
    setEditing(index);
    onEditingChange?.(index !== null);
  }
  function save(rule: QuotaSpec, index: number) {
    const next = [...rules];
    next[index] = rule;
    onChange(next);
    edit(null);
  }
  return (
    <div className="flex flex-col gap-2">
      {rules.map((rule, index) => (
        <div className="flex flex-col gap-2" key={index}>
          <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border px-3 py-2">
            <span>
              {t(`metric.${rule.metric}`)} · <QuotaAmount metric={rule.metric} value={rule.limit} /> ·{" "}
              <QuotaPeriodLabel period={rule.period} />
            </span>
            <div className="flex gap-1">
              <Button
                type="button"
                size="sm"
                variant="ghost"
                aria-expanded={editing === index}
                onClick={() => edit(editing === index ? null : index)}
              >
                {t("editRule")}
              </Button>
              <Button
                type="button"
                size="sm"
                variant="ghost"
                onClick={() => {
                  onChange(rules.filter((_, i) => index !== i));
                  edit(null);
                }}
              >
                {t("removeRule")}
              </Button>
            </div>
          </div>
          {editing === index && (
            <QuotaFields
              spec={rule}
              relative={relative}
              onSave={(value) => save(value, index)}
              onCancel={() => edit(null)}
            />
          )}
        </div>
      ))}
      {editing === rules.length ? (
        <QuotaFields relative={relative} onSave={(value) => save(value, rules.length)} onCancel={() => edit(null)} />
      ) : (
        <Button type="button" className="self-start" variant="outline" size="sm" onClick={() => edit(rules.length)}>
          <Plus data-icon="inline-start" />
          {t("addRule")}
        </Button>
      )}
    </div>
  );
}

export function QuotaEditor({
  ownerType,
  ownerId,
  canAdd = true,
}: {
  ownerType: QuotaOwnerType;
  ownerId: number;
  canAdd?: boolean;
}) {
  const t = useTranslations("budget");
  const rules = useQuotas(ownerType, ownerId);
  const change = useQuotaChange(ownerType);
  const [adding, setAdding] = useState(false);
  return (
    <section className="flex min-w-0 flex-col gap-3 rounded-md border bg-card p-3" aria-label={t("quotaRules")}>
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h3 className="font-medium">{t("quotaRules")}</h3>
        {canAdd && !adding && !rules.isError && (
          <Button
            variant="outline"
            size="sm"
            onClick={() => {
              change.reset();
              setAdding(true);
            }}
          >
            <Plus data-icon="inline-start" />
            {t("addRule")}
          </Button>
        )}
      </div>
      {rules.isPending && <Skeleton className="h-8" />}
      {rules.isError && (
        <Alert variant="destructive">
          <AlertDescription>{t("loadError")}</AlertDescription>
        </Alert>
      )}
      {!adding && rules.data?.length === 0 && <p className="text-sm text-muted-foreground">{t("noRules")}</p>}
      {rules.data?.map((rule) => (
        <QuotaRecordRow key={rule.id} rule={rule} />
      ))}
      {adding && (
        <QuotaFields
          relative={ownerType === "funding_source"}
          pending={change.isPending}
          onCancel={() => setAdding(false)}
          onSave={(spec) =>
            change.mutate(
              { kind: "create", owner_type: ownerType, owner_id: ownerId, spec },
              { onSuccess: () => setAdding(false) },
            )
          }
        />
      )}
      {adding && change.isError && (
        <Alert variant="destructive">
          <AlertDescription>{t("saveError")}</AlertDescription>
        </Alert>
      )}
    </section>
  );
}

function QuotaRecordRow({ rule }: { rule: QuotaRecord }) {
  const t = useTranslations("budget");
  const [now] = useState(() => Math.floor(Date.now() / 1000));
  const spec = recordQuota(rule);
  const expired = rule.expires_at > 0 && rule.expires_at <= now;
  const active = !expired && !rule.ended && rule.starts_at <= now;
  const { periodStart, resetAt } = nextQuotaPeriod(spec.period, now);
  const usage = useQuotaUsage(rule.id, periodStart, active);
  const change = useQuotaChange(rule.owner_type);
  const [mode, setMode] = useState<"edit" | "usage" | "end" | null>(null);
  const [amount, setAmount] = useState("");
  const used = usage.data?.data?.[0]?.used ?? 0;
  const parsed = parseQuotaAmount(amount, isMoney(rule.metric));
  const error = change.isError || usage.isError;
  return (
    <div className="flex flex-col gap-3 rounded-md border p-3">
      <div className="flex flex-wrap items-center justify-between gap-2 text-sm">
        <div className="flex flex-wrap items-center gap-2">
          <span className="font-medium">{t(`period.${spec.period.kind}`)}</span>
          <Badge variant="outline">
            {t(
              rule.ended
                ? "ended"
                : expired
                  ? "expired"
                  : !active
                    ? "scheduled"
                    : usage.isSuccess && used >= rule.limit
                      ? "exhausted"
                      : "active",
            )}
          </Badge>
        </div>
        {active && (
          <div className="flex flex-wrap gap-1">
            <Button
              variant="ghost"
              size="sm"
              aria-expanded={mode === "edit"}
              onClick={() => {
                change.reset();
                setMode(mode === "edit" ? null : "edit");
              }}
            >
              <ChevronDown data-icon="inline-start" />
              {t("editRule")}
            </Button>
            <Button
              variant="ghost"
              size="sm"
              disabled={!usage.isSuccess}
              onClick={() => {
                change.reset();
                setMode("usage");
                setAmount(String(used / (isMoney(rule.metric) ? UNIT_QUOTA_SCALE : 1)));
              }}
            >
              {t("correctUsage")}
            </Button>
            <Button
              variant="ghost"
              size="sm"
              onClick={() => {
                change.reset();
                setMode("end");
              }}
            >
              {t("endRule")}
            </Button>
          </div>
        )}
      </div>
      {active && usage.isSuccess ? (
        <QuotaMeasure {...{ metric: rule.metric, used, limit: rule.limit, resetAt, period: spec.period }} />
      ) : active && usage.isPending ? (
        <Skeleton className="h-8" />
      ) : (
        <div className="text-sm">
          {t(`metric.${rule.metric}`)} · <QuotaAmount metric={rule.metric} value={rule.limit} /> ·{" "}
          <QuotaPeriodLabel period={spec.period} />
          {rule.expires_at > 0 && (
            <>
              {" "}
              · <BudgetDate seconds={rule.expires_at} />
            </>
          )}
        </div>
      )}
      {mode === "edit" && (
        <QuotaFields
          spec={spec}
          relative={false}
          pending={change.isPending}
          onCancel={() => setMode(null)}
          onSave={(value) =>
            change.mutate({ kind: "edit", id: rule.id, spec: value }, { onSuccess: () => setMode(null) })
          }
        />
      )}
      {mode === "usage" && (
        <div className="flex flex-wrap items-end gap-2">
          <Field className="max-w-48">
            <FieldLabel htmlFor={`quota-used-${rule.id}`}>{t(isMoney(rule.metric) ? "usedUsd" : "used")}</FieldLabel>
            <Input
              id={`quota-used-${rule.id}`}
              inputMode="decimal"
              value={amount}
              onChange={(e) => setAmount(e.target.value)}
            />
          </Field>
          <Button size="sm" variant="ghost" onClick={() => setMode(null)}>
            {t("cancel")}
          </Button>
          <Button
            size="sm"
            disabled={parsed === null || change.isPending}
            onClick={() =>
              parsed !== null &&
              change.mutate(
                { kind: "usage", id: rule.id, period_start: periodStart, used: parsed },
                { onSuccess: () => setMode(null) },
              )
            }
          >
            {t("save")}
          </Button>
        </div>
      )}
      {mode === "end" && (
        <div className="flex flex-wrap items-center gap-2">
          <p className="flex-1 text-sm">{t("endRuleConfirm")}</p>
          <Button size="sm" variant="ghost" onClick={() => setMode(null)}>
            {t("cancel")}
          </Button>
          <Button
            size="sm"
            variant="destructive"
            disabled={change.isPending}
            onClick={() => change.mutate({ kind: "end", id: rule.id }, { onSuccess: () => setMode(null) })}
          >
            {t("endRule")}
          </Button>
        </div>
      )}
      {error && (
        <Alert variant="destructive">
          <AlertDescription>{t(change.isError ? "saveError" : "loadError")}</AlertDescription>
        </Alert>
      )}
    </div>
  );
}
