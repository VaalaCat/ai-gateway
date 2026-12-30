"use client";

import Link from "next/link";
import { useTranslations } from "next-intl";
import { Button } from "@/components/ui/button";
import { DropdownMenu, DropdownMenuContent, DropdownMenuGroup, DropdownMenuItem, DropdownMenuTrigger } from "@/components/ui/dropdown-menu";
import type { FilterSpec, FilterValues } from "@/components/data-table/filter-spec";
import type { LogFundingSource } from "@/lib/types/budget";
import { parsePositiveDecimal } from "@/lib/utils/decimal";

export function fundingSourceLogFilters(isAdmin: boolean, labels: { source: string; plan: string; selectUser: string }): FilterSpec {
  return {
    funding_source_id: {
      kind: "picker", entity: "funding-source", label: labels.source, advanced: true,
      ...(isAdmin ? {
        placeholder: labels.selectUser,
        pickerQuery: (values: FilterValues) => {
          const ownerUserId = parsePositiveDecimal(values.user_id);
          return { ownerUserId, disabled: !ownerUserId && !values.funding_source_id };
        },
      } : {}),
    },
    ...(isAdmin ? { plan_id: { kind: "picker", entity: "billing-plan", label: labels.plan, advanced: true } } : {}),
  };
}

export function FundingSourceLogValue({ source, onSelect }: { source: LogFundingSource; onSelect?: (id: number) => void }) {
  const t = useTranslations("budget");
  const id = source.funding_source_id;
  const label = id
    ? source.plan_id === 0 ? t("wallet") : `${source.funding_source_name ? `${source.funding_source_name} ` : ""}#${id}`
    : t(source.free === true ? "freeSource" : "unknownSource");
  if (!id || !onSelect) return <span className="block max-w-48 truncate" title={label}>{label}</span>;
  return (
    <Button
      type="button" variant="link" size="xs" className="max-w-48 px-0" title={label}
      onClick={(event) => { event.stopPropagation(); onSelect(id); }}
    >
      <span className="truncate">{label}</span>
    </Button>
  );
}

export function FundingSourceLogMenu({ fundingSourceId, userId }: { fundingSourceId: number; userId?: number }) {
  const t = useTranslations("budget");
  if (fundingSourceId <= 0) return null;
  const query = new URLSearchParams({ funding_source_id: String(fundingSourceId) });
  if (userId) query.set("user_id", String(userId));
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild><Button type="button" variant="outline" size="sm">{t("viewLogs")}</Button></DropdownMenuTrigger>
      <DropdownMenuContent align="end">
        <DropdownMenuGroup>
          <DropdownMenuItem asChild><Link href={`/logs/?${query}`}>{t("viewUsageLogs")}</Link></DropdownMenuItem>
          <DropdownMenuItem asChild><Link href={`/api-logs/?${query}`}>{t("viewAPILogs")}</Link></DropdownMenuItem>
        </DropdownMenuGroup>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
