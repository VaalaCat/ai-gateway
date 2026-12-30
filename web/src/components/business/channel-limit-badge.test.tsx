import { render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import type { Channel } from "@/lib/types";
import { ChannelLimitBadge } from "./channel-limit-badge";

vi.mock("next-intl", () => ({ useLocale: () => "en", useTranslations: () => (key: string) => key }));

describe("ChannelLimitBadge", () => {
  it("shows a reached cutoff on a still-enabled channel", () => {
    render(<ChannelLimitBadge channel={{ status: 1, disable_at: 1 } as Channel} />);
    expect(screen.getByText(/channelCutoffPast/)).toBeVisible();
    expect(screen.queryByText("manualDisabled")).not.toBeInTheDocument();
  });
  it("distinguishes manual disable from the independent consecutive-error state", () => {
    const {rerender}=render(<ChannelLimitBadge channel={{status:0} as Channel}/>);
    expect(screen.getByText("manualDisabled")).toBeVisible();
    rerender(<ChannelLimitBadge channel={{status:0,auto_ban_state:{tripped:true}} as Channel}/>);
    expect(screen.queryByText("manualDisabled")).not.toBeInTheDocument();
  });
});
