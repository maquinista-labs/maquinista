import { Badge } from "@/components/ui/badge";
import { cn } from "@/lib/utils";
import type { VmInfo, VmInstanceState } from "@/lib/types";

// BackendBadge — the execution-substrate chip (MAQ-58). Every agent
// row carries one: `vm` (firecracker microVM, highlighted) or `tmux`
// (shared-host window, deliberately quiet). VM rows additionally show
// the instance state derived from the sandbox store when it knows it.
//
// stateClass: running green, adopted amber (VM up, row parked — the
// reconcile promotion window), hibernated blue, stopped gray, absent
// outline (nothing on disk — never booted here, or store cleaned).

export function vmStateLabel(state: VmInstanceState): string {
  switch (state) {
    case "running":
      return "running";
    case "adopted":
      return "adopted";
    case "hibernated":
      return "hibernated";
    case "stopped":
      return "stopped";
    case "absent":
      return "no instance";
  }
}

export function vmStateClass(state: VmInstanceState): string {
  switch (state) {
    case "running":
      return "border-status-success/40 bg-status-success/10 text-status-success";
    case "adopted":
      return "border-status-warning/40 bg-status-warning/10 text-status-warning";
    case "hibernated":
      return "border-status-info/40 bg-status-info/10 text-status-info";
    case "stopped":
      return "border-status-neutral/40 bg-status-neutral/10 text-status-neutral";
    case "absent":
      return "";
  }
}

export function BackendBadge({
  runner,
  vm,
  size = "sm",
}: {
  runner: string;
  vm?: VmInfo | null;
  /** sm = list card, lg = detail header */
  size?: "sm" | "lg";
}) {
  const isVm = runner === "vm";
  return (
    <span className="inline-flex items-center gap-1">
      <Badge
        data-testid="agent-backend-badge"
        data-backend={isVm ? "vm" : "tmux"}
        variant={isVm ? "default" : "outline"}
        className={cn(
          size === "lg"
            ? "h-6 px-2.5 text-[13px]"
            : "h-4 px-1 font-mono text-[10px] leading-none",
          isVm && "bg-backend-vm text-backend-vm-foreground",
        )}
      >
        {isVm ? "vm" : "tmux"}
      </Badge>
      {isVm && vm && (
        <Badge
          data-testid="agent-vm-state"
          data-vm-state={vm.state}
          variant="outline"
          className={cn(
            size === "lg"
              ? ""
              : "h-4 px-1 font-mono text-[10px] leading-none",
            vmStateClass(vm.state),
          )}
        >
          {vmStateLabel(vm.state)}
        </Badge>
      )}
    </span>
  );
}
