import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { FormProvider, useForm } from "react-hook-form";
import { afterEach, expect, it, vi } from "vitest";

import { MembersRowEditor } from "./members-row-editor";
import { routingMemberSchema, type RoutingFormValues } from "./routing-form/types";

vi.mock("next-intl", () => ({ useTranslations: () => (key: string) => key }));
vi.mock("@/lib/api/client", () => ({
  api: {
    get: async (path: string) => {
      if (path === "/admin/model-routings/candidates") {
        return { models: ["gpt-6.2-sol"], global_routings: ["gpt-6.2-sol"] };
      }
      if (path === "/model-routings/global-routing-names") {
        return { names: ["gpt-6.2-sol"] };
      }
      throw new Error(`Unexpected request: ${path}`);
    },
  },
}));

afterEach(() => vi.unstubAllGlobals());

it.each([
  { apiMode: "admin" as const },
  { apiMode: "user" as const, tokenKey: "sk-test" },
  { apiMode: "admin" as const, tokenKey: "sk-test", limitCandidatesToToken: true },
])("shows both same-name options and saves the model kind ($apiMode, token: $tokenKey)", async (options) => {
  Element.prototype.scrollIntoView ??= () => {};
  const saveMember = vi.fn();
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.stubGlobal("fetch", async (path: string, init: RequestInit) => {
    if (path === "/v1/routing-member-candidates" && new Headers(init.headers).get("Authorization") === "Bearer sk-test") {
      return Response.json({ models: ["gpt-6.2-sol"], visible_refs: ["gpt-6.2-sol"] });
    }
    return new Response(null, { status: 404 });
  });

  function TestForm() {
    const form = useForm<RoutingFormValues>({
      defaultValues: { name: "coding-claw-smart", members: [{ ref: "", priority: 0, weight: 1 }] },
    });
    return (
      <FormProvider {...form}>
        <form onSubmit={form.handleSubmit(({ members }) => saveMember(routingMemberSchema.parse(members[0])))}>
          <MembersRowEditor form={form} index={0} onRemove={() => {}} {...options} />
          <button type="submit">Save</button>
        </form>
      </FormProvider>
    );
  }

  render(<QueryClientProvider client={queryClient}><TestForm /></QueryClientProvider>);
  await userEvent.click(screen.getByRole("combobox"));

  const models = await screen.findByRole("group", { name: "refKindModel" });
  const routings = screen.getByRole("group", { name: "refKindRouting" });
  expect(within(routings).getByRole("option", { name: /gpt-6.2-sol/ })).toBeVisible();
  await userEvent.click(within(models).getByRole("option", { name: /gpt-6.2-sol/ }));
  await userEvent.click(screen.getByRole("button", { name: "Save" }));

  expect(saveMember).toHaveBeenCalledWith({ ref: "gpt-6.2-sol", kind: "model", priority: 0, weight: 1 });
});
