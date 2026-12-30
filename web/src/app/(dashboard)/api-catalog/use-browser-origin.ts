"use client";

import { useSyncExternalStore } from "react";

const subscribeBrowserOrigin = () => () => {};

export function useBrowserOrigin() {
  return useSyncExternalStore(
    subscribeBrowserOrigin,
    () => window.location.origin,
    () => "",
  );
}
