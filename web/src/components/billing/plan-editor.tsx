"use client";
import { useState } from "react";
import { useTranslations } from "next-intl";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Field, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Switch } from "@/components/ui/switch";
import { Textarea } from "@/components/ui/textarea";
import { useSavePlan } from "@/lib/api/budget";
import type { BillingPlan, QuotaSpec } from "@/lib/types/budget";
import { UNIT_QUOTA_SCALE } from "@/lib/utils/format";
import { QuotaSpecList } from "./quota-editor";
import { parseQuotaAmount } from "./quota-period";

export function PlanEditor({ plan, onClose }: { plan?: BillingPlan; onClose: () => void }) {
  const t = useTranslations("budget");
  const save = useSavePlan();
  const [name, setName] = useState(plan?.name ?? "");
  const [description, setDescription] = useState(plan?.description ?? "");
  const [price, setPrice] = useState(String((plan?.price ?? 0) / UNIT_QUOTA_SCALE));
  const [days, setDays] = useState(String(plan?.duration_days ?? 30));
  const [priority, setPriority] = useState(String(plan?.priority ?? 0));
  const [purchasable, setPurchasable] = useState(plan?.purchasable ?? true);
  const [quotas, setQuotas] = useState<QuotaSpec[]>(plan?.quotas ?? []);
  const [editing, setEditing] = useState(false);
  const amount = parseQuotaAmount(price, true),
    duration = parseQuotaAmount(days, false),
    order = parseQuotaAmount(priority, false, true);
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open && !save.isPending) onClose();
      }}
    >
      <DialogContent className="max-h-[90dvh] overflow-y-auto sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>{t(plan ? "editPlan" : "newPlan")}</DialogTitle>
          <DialogDescription>{t("planAdminDescription")}</DialogDescription>
        </DialogHeader>
        <FieldGroup className="gap-3">
          <Field>
            <FieldLabel htmlFor="package-name">{t("planName")}</FieldLabel>
            <Input id="package-name" maxLength={64} value={name} onChange={(e) => setName(e.target.value)} />
          </Field>
          <Field>
            <FieldLabel htmlFor="package-description">{t("planDescription")}</FieldLabel>
            <Textarea id="package-description" value={description} onChange={(e) => setDescription(e.target.value)} />
          </Field>
          <FieldGroup className="grid gap-3 sm:grid-cols-3">
            <Field>
              <FieldLabel htmlFor="package-price">{t("price")}</FieldLabel>
              <Input id="package-price" inputMode="decimal" value={price} onChange={(e) => setPrice(e.target.value)} />
            </Field>
            <Field>
              <FieldLabel htmlFor="package-days">{t("validDays")}</FieldLabel>
              <Input id="package-days" inputMode="numeric" value={days} onChange={(e) => setDays(e.target.value)} />
            </Field>
            <Field>
              <FieldLabel htmlFor="package-priority">{t("priority")}</FieldLabel>
              <Input
                id="package-priority"
                inputMode="numeric"
                value={priority}
                onChange={(e) => setPriority(e.target.value)}
              />
            </Field>
          </FieldGroup>
          <Field orientation="horizontal">
            <FieldLabel htmlFor="package-purchasable">{t("allowPurchase")}</FieldLabel>
            <Switch id="package-purchasable" checked={purchasable} onCheckedChange={setPurchasable} />
          </Field>
        </FieldGroup>
        <section className="flex flex-col gap-2">
          <h3 className="font-medium">{t("quotaRules")}</h3>
          <QuotaSpecList rules={quotas} onChange={setQuotas} onEditingChange={setEditing} />
        </section>
        {save.isError && (
          <Alert variant="destructive">
            <AlertDescription>{t("saveError")}</AlertDescription>
          </Alert>
        )}
        <DialogFooter>
          <Button variant="outline" onClick={onClose} disabled={save.isPending}>
            {t("cancel")}
          </Button>
          <Button
            disabled={
              !name.trim() ||
              amount === null ||
              !duration ||
              duration > 36500 ||
              order === null ||
              !quotas.length ||
              editing ||
              save.isPending
            }
            onClick={() => {
              if (amount !== null && duration && order !== null)
                save.mutate(
                  {
                    id: plan?.id,
                    name: name.trim(),
                    description,
                    price: amount,
                    duration_days: duration,
                    priority: order,
                    purchasable,
                    quotas,
                  },
                  { onSuccess: onClose },
                );
            }}
          >
            {t("save")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
