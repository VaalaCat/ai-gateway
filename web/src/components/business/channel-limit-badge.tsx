"use client";

import { useState } from "react";
import { useTranslations } from "next-intl";
import { Badge } from "@/components/ui/badge";
import type { Channel } from "@/lib/types";
import { BudgetDate } from "@/components/billing/quota-editor";

export function ChannelLimitBadge({channel}:{channel:Channel}) {
  const t=useTranslations("budget");
  const [now]=useState(()=>Math.floor(Date.now()/1000));
  const cutoff=channel.disable_at??0;
  const rules=channel.quotas?.length??0;
  return <>
    {channel.status===0&&!channel.auto_ban_state?.tripped&&<Badge variant="outline">{t("manualDisabled")}</Badge>}
    {cutoff>0&&<Badge variant={cutoff<=now?"destructive":"outline"}>{t(cutoff<=now?"channelCutoffPast":"channelCutoff")}: <BudgetDate seconds={cutoff}/></Badge>}
    {rules>0&&<Badge variant="secondary">{t("rulesConfigured",{count:rules})}</Badge>}
  </>;
}
