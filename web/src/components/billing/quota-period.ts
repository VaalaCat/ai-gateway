import type { PeriodKind, QuotaMetric, QuotaPeriod, QuotaRecord, QuotaSpec } from "@/lib/types/budget";
import { UNIT_QUOTA_SCALE } from "@/lib/utils/format";

export const quotaMetrics = ["raw_cost", "billed_cost", "tokens", "calls"] as const;
export const quotaPeriods = ["lifetime", "interval", "daily", "weekly", "monthly"] as const;
export const isMoney = (metric: QuotaMetric) => metric === "raw_cost" || metric === "billed_cost";

export function parseQuotaAmount(value: string, money: boolean, allowNegative = false) {
  if (!(money ? /^-?\d+(\.\d{1,5})?$/ : /^-?\d+$/).test(value.trim())) return null;
  const scaled = Math.round(Number(value) * (money ? UNIT_QUOTA_SCALE : 1));
  return Number.isSafeInteger(scaled) && (allowNegative || scaled >= 0) ? scaled : null;
}

const dateFormatters = new Map<string, Intl.DateTimeFormat>();
function localParts(seconds: number, zone: string) {
  let formatter = dateFormatters.get(zone);
  if (!formatter) {
    formatter = new Intl.DateTimeFormat("en-CA", {
      timeZone: zone,
      year: "numeric",
      month: "2-digit",
      day: "2-digit",
      hour: "2-digit",
      minute: "2-digit",
      second: "2-digit",
      hourCycle: "h23",
    });
    dateFormatters.set(zone, formatter);
  }
  const parts = Object.fromEntries(
    formatter.formatToParts(seconds * 1000).map(({ type, value }) => [type, Number(value)]),
  );
  return {
    year: parts.year,
    month: parts.month - 1,
    day: parts.day,
    hour: parts.hour,
    minute: parts.minute,
    second: parts.second,
  };
}

function localSeconds(
  zone: string,
  year: number,
  month: number,
  day: number,
  hour: number,
  minute: number,
  second = 0,
) {
  const target = Date.UTC(year, month, day, hour, minute, second) / 1000;
  let candidate = target;
  for (let i = 0; i < 3; i++) {
    const p = localParts(candidate, zone);
    const next = candidate + target - Date.UTC(p.year, p.month, p.day, p.hour, p.minute, p.second) / 1000;
    if (next === candidate) break;
    candidate = next;
  }
  return candidate;
}

export function validAnchor(anchor?: string) {
  return !!anchor && !anchor.startsWith("0001-01-01") && Number.isFinite(Date.parse(anchor));
}

export function calendarQuotaPeriod(period: QuotaPeriod) {
  const hasAnchor = validAnchor(period.anchor);
  const zone = hasAnchor ? period.timezone || "UTC" : "UTC";
  const seconds = hasAnchor ? Date.parse(period.anchor!) / 1000 : period.kind === "monthly" ? 0 : 345600;
  const origin = localParts(seconds, zone);
  const clock = [origin.hour, origin.minute, ...(origin.second ? [origin.second] : [])]
    .map((value) => String(value).padStart(2, "0"))
    .join(":");
  return { zone, origin, seconds, clock };
}

export function nextQuotaPeriod(period: QuotaPeriod, now: number, fallbackAnchor = 0) {
  const anchor = validAnchor(period.anchor) ? Date.parse(period.anchor!) / 1000 : undefined;
  if (period.kind === "lifetime") return { periodStart: 0, resetAt: 0 };
  if (period.kind === "interval") {
    const length = period.duration_seconds ?? 0;
    if (length <= 0) return { periodStart: 0, resetAt: 0 };
    const origin = anchor ?? fallbackAnchor;
    const periodStart = origin + Math.floor((now - origin) / length) * length;
    return { periodStart, resetAt: periodStart + length };
  }
  const { zone, origin } = calendarQuotaPeriod(period);
  const here = localParts(now, zone);
  const localDate = (y: number, m: number, d: number) =>
    localSeconds(zone, y, m, d, origin.hour, origin.minute, origin.second);
  if (period.kind === "monthly") {
    const start = (month: number) =>
      localDate(here.year, month, Math.min(origin.day, new Date(Date.UTC(here.year, month + 1, 0)).getUTCDate()));
    const m = start(here.month) > now ? here.month - 1 : here.month;
    return { periodStart: start(m), resetAt: start(m + 1) };
  }
  const step = period.kind === "weekly" ? 7 : 1;
  const weekday = (p: typeof here) => new Date(Date.UTC(p.year, p.month, p.day)).getUTCDay();
  let day = here.day - (step === 7 ? (weekday(here) - weekday(origin) + 7) % 7 : 0);
  if (localDate(here.year, here.month, day) > now) day -= step;
  return { periodStart: localDate(here.year, here.month, day), resetAt: localDate(here.year, here.month, day + step) };
}

export interface QuotaDraft {
  metric: QuotaMetric;
  limit: string;
  kind: PeriodKind;
  zone: string;
  clock: string;
  day: string;
  weekday: string;
  hours: string;
  anchor?: string;
}
export function quotaDraft(spec?: QuotaSpec): QuotaDraft {
  const period = spec?.period;
  const zone = period?.timezone || "UTC";
  const anchor = validAnchor(period?.anchor) ? period!.anchor : undefined;
  const p = anchor ? localParts(Date.parse(anchor) / 1000, zone) : null;
  return {
    metric: spec?.metric ?? "calls",
    limit: spec ? String(spec.limit / (isMoney(spec.metric) ? UNIT_QUOTA_SCALE : 1)) : "",
    kind: period?.kind ?? "lifetime",
    zone,
    clock: p ? `${String(p.hour).padStart(2, "0")}:${String(p.minute).padStart(2, "0")}` : "00:00",
    day: String(p?.day ?? 1),
    weekday: String(p ? new Date(Date.UTC(p.year, p.month, p.day)).getUTCDay() : 1),
    hours: String((period?.duration_seconds ?? 18000) / 3600),
    anchor,
  };
}
export function quotaSpec(draft: QuotaDraft, original?: QuotaSpec): QuotaSpec | null {
  const limit = parseQuotaAmount(draft.limit, isMoney(draft.metric));
  if (limit === null) return null;
  const period: QuotaPeriod = { kind: draft.kind };
  if (draft.kind === "interval") {
    const seconds = Math.round(Number(draft.hours) * 3600);
    if (!Number.isSafeInteger(seconds) || seconds <= 0 || seconds > 9223372036) return null;
    period.duration_seconds = seconds;
    if (original?.period.kind === "interval" && draft.anchor) {
      period.anchor = draft.anchor;
      period.timezone = original.period.timezone;
    }
  } else if (draft.kind !== "lifetime") {
    const [hour, minute] = draft.clock.split(":").map(Number);
    const day = Number(draft.day),
      weekday = Number(draft.weekday);
    if (
      !/^\d{2}:\d{2}$/.test(draft.clock) ||
      hour > 23 ||
      minute > 59 ||
      !Number.isInteger(day) ||
      day < 1 ||
      day > 31 ||
      !Number.isInteger(weekday) ||
      weekday < 0 ||
      weekday > 6
    )
      return null;
    try {
      const before = quotaDraft(original);
      if (
        original &&
        before.kind === draft.kind &&
        before.zone === draft.zone &&
        before.clock === draft.clock &&
        before.day === draft.day &&
        before.weekday === draft.weekday
      )
        return { metric: draft.metric, limit, period: original.period };
      const d = draft.kind === "monthly" ? day : draft.kind === "weekly" ? 2 + weekday : 1;
      period.anchor = new Date(localSeconds(draft.zone, 2022, 0, d, hour, minute) * 1000).toISOString();
      period.timezone = draft.zone;
    } catch {
      return null;
    }
  }
  return { metric: draft.metric, limit, period };
}
export function recordQuota(rule: QuotaRecord): QuotaSpec {
  return {
    metric: rule.metric,
    limit: rule.limit,
    period: {
      kind: rule.period_kind,
      timezone: rule.period_timezone || "UTC",
      duration_seconds: rule.period_duration_seconds,
      ...(rule.period_anchor !== 0 ? { anchor: new Date(rule.period_anchor * 1000).toISOString() } : {}),
    },
  };
}
