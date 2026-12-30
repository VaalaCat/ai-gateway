import { fireEvent, render, screen } from "@testing-library/react";
import { NextIntlClientProvider } from "next-intl";
import { describe, expect, it, vi } from "vitest";
import en from "@/i18n/en.json";
import { QuotaSpecList } from "./quota-editor";
import { nextQuotaPeriod, quotaDraft, quotaSpec } from "./quota-period";

describe("quota period editing", () => {
  it("reopens a monthly rule on the 15th at 10:00 in its selected timezone", () => {
    const draft = {
      ...quotaDraft(),
      limit: "20",
      kind: "monthly" as const,
      day: "15",
      clock: "10:00",
      zone: "Asia/Shanghai",
    };
    const saved = quotaSpec(draft)!;
    expect(saved.period.anchor).toMatch(/T02:00:00.000Z$/);
    expect(quotaDraft(saved)).toMatchObject({ kind: "monthly", day: "15", clock: "10:00", zone: "Asia/Shanghai" });
    expect(nextQuotaPeriod(saved.period, Date.parse("2027-02-14T12:00Z") / 1000).resetAt).toBe(
      Date.parse("2027-02-15T02:00Z") / 1000,
    );
  });
  it("keeps a five-hour interval relative to subscription activation", () => {
    const saved = quotaSpec({ ...quotaDraft(), limit: "20", kind: "interval", hours: "5" })!;
    expect(saved.period).toEqual({ kind: "interval", duration_seconds: 18000 });
    expect(quotaDraft(saved).hours).toBe("5");
  });
  it("previews the actual five-hour boundary and keeps it after saving and reopening", () => {
    vi.spyOn(Date, "now").mockReturnValue(Date.parse("2027-01-03T10:17:00Z"));
    const saved = quotaSpec({ ...quotaDraft(), limit: "20", kind: "interval", hours: "5" })!;
    function view(rules: (typeof saved)[]) {
      return (
        <NextIntlClientProvider locale="en" messages={en}>
          <QuotaSpecList rules={rules} onChange={onChange} relative={false} />
        </NextIntlClientProvider>
      );
    }
    const onChange = vi.fn();
    try {
      const { rerender } = render(view([saved]));
      fireEvent.click(screen.getByRole("button", { name: "Edit rule" }));
      const next = nextQuotaPeriod(saved.period, Date.now() / 1000).resetAt;
      expect(next).toBe(Date.parse("2027-01-03T11:00:00Z") / 1000);
      const expected = new Intl.DateTimeFormat("en", { dateStyle: "medium", timeStyle: "short" }).format(next * 1000);
      expect(screen.getByText(/Next reset preview/)).toHaveTextContent(expected);
      fireEvent.click(screen.getByRole("button", { name: "Save rule" }));
      expect(onChange).toHaveBeenCalledWith([saved]);
      rerender(view(onChange.mock.calls[0][0]));
      fireEvent.click(screen.getByRole("button", { name: "Edit rule" }));
      expect(screen.getByText(/Next reset preview/)).toHaveTextContent(expected);
    } finally {
      vi.restoreAllMocks();
    }
  });
});
