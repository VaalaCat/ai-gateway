"use client";

import { useId, useState } from "react";
import { useTranslations } from "next-intl";
import { toast } from "sonner";

import { DateTimePicker } from "@/components/business/date-picker/date-time-picker";
import { EntityMultiPicker } from "@/components/business/entity-picker/entity-multi-picker";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Field, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { TagInput } from "@/components/ui/tag-input";
import { formatErrorToast } from "@/lib/api/error-toast";
import { useBatchEditTokens } from "@/lib/api/tokens";
import type { BatchEditTokenFields } from "@/lib/api/tokens";
import { serializeModels } from "@/lib/parse-models";
import type { APIRoleMode, TokenTraceMode } from "@/lib/types";

const MAX_BATCH_EDIT_IDS = 500;

interface TokenBatchEditDialogProps {
  ids: number[];
  isAdmin: boolean;
  canEditModelWhitelist: boolean;
  onClose: () => void;
  onSucceeded: () => void;
}

// 显示令牌批量修改对话框，提交勾选的字段。
export function TokenBatchEditDialog({ ids, isAdmin, canEditModelWhitelist, onClose, onSucceeded }: TokenBatchEditDialogProps) {
  // 1. 初始化这次修改的字段和目标。
  const t = useTranslations("tokens");
  const tc = useTranslations("common");
  const fieldIdPrefix = useId();
  const batchEdit = useBatchEditTokens();
  const [selectedFields, setSelectedFields] = useState<string[]>([]);
  const [status, setStatus] = useState("1");
  const [traceEnabled, setTraceEnabled] = useState(false);
  const [traceMode, setTraceMode] = useState<TokenTraceMode>("full");
  const [byokOnly, setByokOnly] = useState(false);
  const [models, setModels] = useState<string[]>([]);
  const [expiredAt, setExpiredAt] = useState<number | null>(null);
  const [channelIds, setChannelIds] = useState<string[]>([]);
  const [apiRoleMode, setApiRoleMode] = useState<APIRoleMode>("inherit");
  const [apiRoleIds, setApiRoleIds] = useState<string[]>([]);
  const uniqueIds = [...new Set(ids)].sort((left, right) => left - right);

  // 2. 列出可编辑的字段、控件和对应的请求值。
  const batchFields = [
    {
      key: "status",
      label: t("batchEditStatus"),
      value: { status: Number(status) },
      control: (
        <Select value={status} onValueChange={setStatus}>
          <SelectTrigger aria-label={t("batchEditStatus")} className="w-full"><SelectValue /></SelectTrigger>
          <SelectContent><SelectGroup>
            <SelectItem value="1">{t("statusEnabled")}</SelectItem>
            <SelectItem value="0">{t("statusDisabled")}</SelectItem>
          </SelectGroup></SelectContent>
        </Select>
      ),
    },
    {
      key: "trace_enabled",
      label: t("traceEnabled"),
      value: { trace_enabled: traceEnabled },
      control: (
        <div className="flex items-center gap-2">
          <Switch aria-label={t("traceEnabled")} checked={traceEnabled} onCheckedChange={setTraceEnabled} />
          <span className="text-meta text-muted-foreground">{traceEnabled ? t("statusEnabled") : t("statusDisabled")}</span>
        </div>
      ),
    },
    {
      key: "trace_mode",
      label: t("traceContent"),
      value: { trace_mode: traceMode },
      control: (
        <Select value={traceMode} onValueChange={(value) => setTraceMode(value as TokenTraceMode)}>
          <SelectTrigger aria-label={t("traceContent")} className="w-full"><SelectValue /></SelectTrigger>
          <SelectContent><SelectGroup>
            <SelectItem value="full">{t("traceModeFull")}</SelectItem>
            <SelectItem value="headers">{t("traceModeHeaders")}</SelectItem>
          </SelectGroup></SelectContent>
        </Select>
      ),
    },
    {
      key: "byok_only",
      label: t("byokOnly"),
      value: { byok_only: byokOnly },
      control: (
        <div className="flex items-center gap-2">
          <Switch aria-label={t("byokOnly")} checked={byokOnly} onCheckedChange={setByokOnly} />
          <span className="text-meta text-muted-foreground">{byokOnly ? t("statusEnabled") : t("statusDisabled")}</span>
        </div>
      ),
    },
    ...(isAdmin || canEditModelWhitelist ? [{
      key: "models",
      label: t("models"),
      value: { models: serializeModels(models) },
      control: <TagInput value={models} onChange={setModels} placeholder={t("allModels")} />,
    }] : []),
    ...(isAdmin ? [
      {
        key: "expired_at",
        label: t("expiredAt"),
        value: { expired_at: expiredAt ?? -1 },
        control: <DateTimePicker value={expiredAt} onChange={setExpiredAt} placeholder={t("neverExpire")} />,
      },
      {
        key: "allowed_channel_ids",
        label: t("batchEditAllowedChannels"),
        value: { allowed_channel_ids: channelIds.map(Number) },
        control: <EntityMultiPicker entity="channel" value={channelIds} onChange={setChannelIds} placeholder={t("batchEditAllChannels")} />,
      },
      {
        key: "api_roles",
        label: t("apiRoleMode"),
        value: { api_role_mode: apiRoleMode, api_role_ids: apiRoleMode === "explicit" ? apiRoleIds.map(Number) : [] },
        control: (
          <div className="flex flex-col gap-2">
            <Select value={apiRoleMode} onValueChange={(value) => setApiRoleMode(value as APIRoleMode)}>
              <SelectTrigger aria-label={t("apiRoleMode")} className="w-full"><SelectValue /></SelectTrigger>
              <SelectContent><SelectGroup>
                <SelectItem value="inherit">{t("apiRoleModeInherit")}</SelectItem>
                <SelectItem value="explicit">{t("apiRoleModeExplicit")}</SelectItem>
              </SelectGroup></SelectContent>
            </Select>
            {apiRoleMode === "explicit" && (
              <EntityMultiPicker entity="api-role" value={apiRoleIds} onChange={setApiRoleIds} placeholder={t("batchEditSelectRoles")} />
            )}
          </div>
        ),
      },
    ] : []),
  ];
  const checkedFields = batchFields.filter(({ key }) => selectedFields.includes(key));
  const tooManyIds = uniqueIds.length > MAX_BATCH_EDIT_IDS;
  const canSubmit = uniqueIds.length > 0 && !tooManyIds && checkedFields.length > 0 && !batchEdit.isPending;

  const handleSubmit = () => {
    // 1. 提取勾选字段并提交。
    if (!canSubmit) return;
    const fields: BatchEditTokenFields = Object.assign({}, ...checkedFields.map(({ value }) => value));
    batchEdit.mutate({ ids: uniqueIds, fields }, {
      // 2. 显示修改数量，清除列表选择并关闭对话框。
      onSuccess: (response) => {
        toast.success(t("batchEditSuccess", { count: response.updated_count }));
        onSucceeded();
        onClose();
      },
    });
  };

  // 3. 显示字段勾选、输入控件和提交结果。
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !batchEdit.isPending) onClose(); }}>
      <DialogContent className="grid-rows-[auto_minmax(0,1fr)_auto] overflow-hidden sm:max-w-xl" showCloseButton={!batchEdit.isPending}>
        <DialogHeader>
          <DialogTitle>{t("batchEditTitle")}</DialogTitle>
          <DialogDescription>{t("batchEditDescription")}</DialogDescription>
        </DialogHeader>
        <FieldGroup className="grid min-h-0 grid-cols-1 items-start gap-4 overflow-y-auto p-1 sm:grid-cols-2">
          {batchFields.map(({ key, label, control }) => {
            const checked = selectedFields.includes(key);
            const id = `${fieldIdPrefix}-${key}`;
            return (
              <Field key={key} className="gap-2" aria-labelledby={`${id}-label`}>
                <FieldLabel id={`${id}-label`} htmlFor={id}>
                  <Checkbox
                    id={id}
                    aria-label={t("batchEditField", { field: label })}
                    checked={checked}
                    onCheckedChange={(next) => setSelectedFields((current) => (
                      next === true ? [...current, key] : current.filter((field) => field !== key)
                    ))}
                    disabled={batchEdit.isPending}
                  />
                  {label}
                </FieldLabel>
                {checked && control}
              </Field>
            );
          })}
        </FieldGroup>
        <div className="flex flex-col gap-2">
          {tooManyIds && (
            <p role="alert" className="text-meta text-destructive">{t("batchEditMaxIds", { limit: MAX_BATCH_EDIT_IDS })}</p>
          )}
          {batchEdit.error && (
            <p role="alert" className="text-meta text-destructive">{formatErrorToast(batchEdit.error, t("batchEditFailed"))}</p>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={onClose} disabled={batchEdit.isPending}>{tc("cancel")}</Button>
            <Button onClick={handleSubmit} disabled={!canSubmit}>
              {batchEdit.isPending ? t("batchEditApplying") : t("batchEditApply", { count: uniqueIds.length })}
            </Button>
          </DialogFooter>
        </div>
      </DialogContent>
    </Dialog>
  );
}
