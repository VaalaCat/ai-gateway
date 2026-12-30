import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";
import { NextIntlClientProvider } from "next-intl";
import { useState } from "react";
import en from "@/i18n/en.json";
import { AccountPanel, PlanShop } from "./account-panel";
import type { BillingAccount, BillingPlan } from "@/lib/types/budget";

const plan: BillingPlan = {
  id: 1,
  name: "Daily pass",
  description: "",
  price: 2_000_000,
  duration_days: 30,
  priority: 1,
  purchasable: true,
  quotas: [
    { metric: "calls", limit: 20, period: { kind: "daily" } },
    { metric: "tokens", limit: 1000, period: { kind: "weekly" } },
  ],
};
const account: BillingAccount = { quota: 10_000_000, used_quota: 0, history: [], history_total: 0, subscriptions: [] };

describe("billing account", () => {
  it("links to both logs by the actual wallet instance and the selected user's ID", async () => {
    render(<NextIntlClientProvider locale="en" messages={en}>
      <AccountPanel account={{ ...account, wallet_funding_source_id: 51 }} userId={2} />
    </NextIntlClientProvider>);
    await userEvent.click(within(screen.getByRole("region", { name: "Wallet" })).getByRole("button", { name: "View logs" }));
    expect(screen.getByRole("menuitem", { name: "Usage logs" })).toHaveAttribute("href", expect.stringMatching(/^\/logs\/?\?funding_source_id=51&user_id=2$/));
    expect(screen.getByRole("menuitem", { name: "API logs" })).toHaveAttribute("href", expect.stringMatching(/^\/api-logs\/?\?funding_source_id=51&user_id=2$/));
  });
  it("shows the new wallet balance, separate rule rows and a purchase record after buying", async () => {
    const buy = vi.fn();
    function Scenario() {
      const [current, setCurrent] = useState(account);
      return (
        <>
          <AccountPanel account={current} />
          <PlanShop
            plans={[plan]}
            balance={current.quota}
            purchase={async (input) => {
              buy(input);
              const source = { id: 2, name: plan.name, starts_at: 1, expires_at: 0, grant_method: "purchase" as const };
              setCurrent({
                ...account,
                quota: 8_000_000,
                subscriptions: [
                  {
                    ...source,
                    quotas: plan.quotas.map((q, i) => ({
                      ...q,
                      id: i + 1,
                      used: i === 0 ? q.limit : 0,
                      period_start: 0,
                      reset_at: 0,
                    })),
                  },
                ],
                history: [
                  {
                    ...source,
                    user_id: 1,
                    plan_id: 1,
                    is_wallet: false,
                    priority: 1,
                    paid_amount: 2_000_000,
                    operation_id: input.operation_id,
                  },
                ],
                history_total: 1,
              });
            }}
          />
        </>
      );
    }
    render(
      <NextIntlClientProvider locale="en" messages={en}>
        <Scenario />
      </NextIntlClientProvider>,
    );
    fireEvent.click(screen.getByRole("button", { name: "Buy plan" }));
    fireEvent.click(screen.getByRole("button", { name: "Confirm purchase" }));
    const wallet = await screen.findByRole("region", { name: "Wallet" });
    expect(await within(wallet).findByText("$ 80.00")).toBeVisible();
    const active = within(screen.getByRole("region", { name: "Active packages" }));
    expect(active.getByRole("progressbar", { name: "Calls" })).toBeVisible();
    expect(active.getByRole("progressbar", { name: "Tokens" })).toBeVisible();
    expect(active.getByText("Daily at 00:00 (UTC)")).toBeVisible();
    expect(active.getByText("Every Monday at 00:00 (UTC)")).toBeVisible();
    expect(active.getByText("Exhausted")).toBeVisible();
    expect(screen.getByRole("heading", { name: "Package history" })).toBeVisible();
    expect(buy).toHaveBeenCalledWith(
      expect.objectContaining({ planId: 1, expected_price: 2_000_000, operation_id: expect.any(String) }),
    );
  });

  it("keeps the same purchase number after a lost response on an HTTP browser", async () => {
    const getRandomValues = vi.fn(crypto.getRandomValues.bind(crypto));
    vi.stubGlobal("crypto", { getRandomValues });
    try {
      const buy = vi.fn().mockRejectedValueOnce(new Error("response lost")).mockResolvedValueOnce(undefined);
      const pass = {
        ...plan,
        quotas: [
          { metric: "calls" as const, limit: 20, period: { kind: "interval" as const, duration_seconds: 18000 } },
        ],
      };
      function Scenario() {
        const [balance, setBalance] = useState(account.quota);
        return (
          <PlanShop
            plans={[pass]}
            balance={balance}
            purchase={async (input) => {
              setBalance(1);
              await buy(input);
            }}
          />
        );
      }
      render(
        <NextIntlClientProvider locale="en" messages={en}>
          <Scenario />
        </NextIntlClientProvider>,
      );
      expect(screen.getByText("Every 5 hours")).toBeVisible();
      fireEvent.click(screen.getByRole("button", { name: "Buy plan" }));
      fireEvent.click(screen.getByRole("button", { name: "Confirm purchase" }));
      expect(await screen.findByText(en.budget.errors.purchaseError)).toBeVisible();
      fireEvent.click(screen.getByRole("button", { name: "Confirm purchase" }));
      await waitFor(() => expect(buy).toHaveBeenCalledTimes(2));
      expect(buy.mock.calls[0]).toEqual(buy.mock.calls[1]);
      expect(getRandomValues).toHaveBeenCalledTimes(1);
      expect(await screen.findByText("Package purchased.")).toBeVisible();
      expect(screen.getByText(en.budget.errors.notEnough)).toBeVisible();
      expect(screen.getByRole("button", { name: "Buy plan" })).toBeDisabled();
    } finally {
      vi.unstubAllGlobals();
    }
  });
});
