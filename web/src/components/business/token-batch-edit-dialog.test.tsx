import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { NextIntlClientProvider } from "next-intl";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import en from "@/i18n/en.json";
import { TokenBatchEditDialog } from "./token-batch-edit-dialog";

const fetchApi = vi.fn<typeof fetch>();

function renderDialog({ ids = [2, 8], isAdmin = false }: { ids?: number[]; isAdmin?: boolean } = {}) {
  return render(
    <QueryClientProvider client={new QueryClient()}>
      <NextIntlClientProvider locale="en" timeZone="UTC" messages={en}>
        <TokenBatchEditDialog
          ids={ids}
          isAdmin={isAdmin}
          canEditModelWhitelist={false}
          onClose={vi.fn()}
          onSucceeded={vi.fn()}
        />
      </NextIntlClientProvider>
    </QueryClientProvider>,
  );
}

describe("TokenBatchEditDialog", () => {
  beforeEach(() => {
    fetchApi.mockReset();
    fetchApi.mockImplementation(async (_path, options) => {
      const { ids } = JSON.parse(String(options?.body));
      return Response.json({ updated_count: ids.length, updated_ids: ids });
    });
    vi.stubGlobal("fetch", fetchApi);
  });

  afterEach(() => vi.unstubAllGlobals());

  it("disables submission until a field is checked", () => {
    renderDialog();

    expect(screen.getByRole("button", { name: "Apply to 2 keys" })).toBeDisabled();
  });

  it("does not offer allowed channel editing to regular users", () => {
    renderDialog();

    expect(screen.queryByRole("checkbox", { name: "Change Allowed channels" })).not.toBeInTheDocument();
  });

  it.each([
    { isAdmin: false, field: "Status", expectedFields: { status: 1 } },
    { isAdmin: true, field: "Allowed channels", expectedFields: { allowed_channel_ids: [] } },
    { isAdmin: true, field: "Expires", expectedFields: { expired_at: -1 } },
  ])("posts only the checked field: $field", async ({ isAdmin, field, expectedFields }) => {
    const user = userEvent.setup();
    renderDialog({ isAdmin });

    await user.click(screen.getByRole("checkbox", { name: `Change ${field}` }));
    await user.click(screen.getByRole("button", { name: "Apply to 2 keys" }));

    await waitFor(() => expect(fetchApi).toHaveBeenCalledExactlyOnceWith("/api/tokens/batch-edit", expect.objectContaining({ method: "POST" })));
    expect(JSON.parse(String(fetchApi.mock.calls[0][1]?.body))).toEqual({ ids: [2, 8], fields: expectedFields });
  });

  it("submits once for 500 unique IDs even when there are duplicates", async () => {
    const user = userEvent.setup();
    const uniqueIds = Array.from({ length: 500 }, (_, index) => index + 1);
    renderDialog({ ids: [2, ...uniqueIds, 500] });

    await user.click(screen.getByRole("checkbox", { name: "Change Status" }));
    await user.click(screen.getByRole("button", { name: "Apply to 500 keys" }));

    await waitFor(() => expect(fetchApi).toHaveBeenCalledTimes(1));
    expect(JSON.parse(String(fetchApi.mock.calls[0][1]?.body))).toEqual({ ids: uniqueIds, fields: { status: 1 } });
  });

  it("does not submit for 501 unique IDs", async () => {
    const user = userEvent.setup();
    renderDialog({ ids: Array.from({ length: 501 }, (_, index) => index + 1) });

    await user.click(screen.getByRole("checkbox", { name: "Change Status" }));
    const apply = screen.getByRole("button", { name: "Apply to 501 keys" });
    expect(apply).toBeDisabled();
    await user.click(apply);

    expect(fetchApi).not.toHaveBeenCalled();
  });
});
