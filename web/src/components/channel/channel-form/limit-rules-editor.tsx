"use client";

import { useTranslations } from "next-intl";
import { DateTimePicker } from "@/components/business/date-picker/date-time-picker";
import { QuotaSpecList } from "@/components/billing/quota-editor";
import type { QuotaSpec } from "@/lib/types/budget";

export function ChannelCutoffEditor({value,onChange}:{value:number;onChange:(seconds:number)=>void}) {
  const t=useTranslations("budget");
  return <div className="flex flex-col gap-2"><DateTimePicker value={value||null} onChange={(v)=>onChange(v??0)} placeholder={t("channelCutoff")}/><p className="text-xs text-muted-foreground">{t("channelCutoffHint")}</p></div>;
}
export function ChannelQuotaRulesEditor({rules,onChange,replacement,onEditingChange}:{rules:QuotaSpec[];onChange:(value:QuotaSpec[])=>void;replacement?:boolean;onEditingChange?:(editing:boolean)=>void}) {
  const t=useTranslations("budget");
  return <div className="flex flex-col gap-2"><p className="text-sm font-medium">{t("quotaRules")}</p>{replacement&&<p className="text-xs text-muted-foreground">{t("channelBatchHint")}</p>}<QuotaSpecList rules={rules} onChange={onChange} relative={false} onEditingChange={onEditingChange}/></div>;
}
