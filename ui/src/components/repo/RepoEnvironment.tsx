/**
 * "Environment override" on a repository (ADR-0093, TODO Dogfood D3): which
 * environment kind the repository's chats prepare before their agent starts.
 *
 * The one-line state row under the git URL says what the server said —
 * `environment · auto (detect)` for the default, or the kind the repository
 * carries (`mise.toml`, `.tool-versions (via mise)`, `flake.nix`,
 * `devbox.json`, `devenv.nix`, `none (base image)`). A row that never had an
 * override reads `auto` — the NOT NULL column's default.
 *
 * `change` opens the picker (Maintainer+, the route's own gate): one Select of
 * the closed vocabulary's seven words and the one `PATCH
 * /projects/{id}/repos/{repoId}` the route offers, sending exactly
 * `{ environment_override: <word> }`. A `400 invalid_environment_override`
 * answer stays on screen as the server wrote it.
 */
import { useEffect, useLayoutEffect, useRef, useState, type FormEvent } from "react";
import { usePatchRepository } from "../../api/queries";
import type { Project, Repository } from "../../api/types";
import { Button } from "../ds/Button";
import { Field, Select } from "../ds/Field";
import { FormError } from "../Feedback";

const FOCUSABLE =
  'button:not([disabled]), [href], input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])';

/** One word of the ADR-0093 closed vocabulary — the column's enum, reused so
 * the patch body carries exactly the type the route accepts. */
type EnvironmentOverride = NonNullable<Repository["environment_override"]>;

/** The closed ADR-0093 vocabulary, in the picker's order: value — option text. */
const CHOICES: Array<{ value: EnvironmentOverride; label: string }> = [
  { value: "auto", label: "Auto — detect from the repository" },
  { value: "none", label: "None — base image only" },
  { value: "mise", label: "mise (mise.toml)" },
  { value: "tool-versions", label: ".tool-versions (via mise)" },
  { value: "flake", label: "Nix flake (flake.nix devShell)" },
  { value: "devbox", label: "devbox (devbox.json)" },
  { value: "devenv", label: "devenv (devenv.nix)" },
];

const STATE_LABELS: Record<EnvironmentOverride, string> = {
  auto: "auto (detect)",
  none: "none (base image)",
  mise: "mise.toml",
  "tool-versions": ".tool-versions (via mise)",
  flake: "flake.nix",
  devbox: "devbox.json",
  devenv: "devenv.nix",
};

/** The override the repository carries; a missing or unknown value reads as
 * the column's `auto` default. */
function currentOverride(repository: Repository): EnvironmentOverride {
  const value = repository.environment_override;
  return typeof value === "string" && Object.hasOwn(STATE_LABELS, value)
    ? (value as EnvironmentOverride)
    : "auto";
}

export interface RepoEnvironmentProps {
  project: Project;
  repository: Repository;
}

export function RepoEnvironment({ project, repository }: RepoEnvironmentProps) {
  const [open, setOpen] = useState(false);
  const canManage = project.my_role === "maintainer";
  const stateLine = `environment · ${STATE_LABELS[currentOverride(repository)]}`;

  return (
    <>
      <div
        className="flex flex-wrap items-center gap-x-2 font-mono text-[11px] text-muted"
        data-testid="repo-environment"
      >
        <span data-testid="repo-environment-state">{stateLine}</span>
        {canManage ? (
          <button
            type="button"
            onClick={() => setOpen(true)}
            className="text-accent-text hover:underline focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-accent"
            data-testid="repo-environment-change"
          >
            change
          </button>
        ) : null}
      </div>
      {open ? (
        <RepoEnvironmentDialog
          project={project}
          repository={repository}
          onClose={() => setOpen(false)}
        />
      ) : null}
    </>
  );
}

interface DialogProps {
  project: Project;
  repository: Repository;
  onClose: () => void;
}

function RepoEnvironmentDialog({ project, repository, onClose }: DialogProps) {
  const patch = usePatchRepository(project.id);
  const containerRef = useRef<HTMLDivElement>(null);
  const openerRef = useRef<Element | null>(null);

  const current = currentOverride(repository);
  const [picked, setPicked] = useState<EnvironmentOverride>(current);

  useLayoutEffect(() => {
    openerRef.current = document.activeElement;
    containerRef.current?.querySelector<HTMLElement>("select, button")?.focus();
    return () => {
      const opener = openerRef.current;
      if (opener instanceof HTMLElement && opener.isConnected) opener.focus();
    };
  }, []);

  useEffect(() => {
    const onKeyDown = (event: globalThis.KeyboardEvent) => {
      if (event.key === "Escape") {
        event.preventDefault();
        onClose();
        return;
      }
      if (event.key !== "Tab") return;
      const container = containerRef.current;
      if (!container) return;
      const focusables = Array.from(container.querySelectorAll<HTMLElement>(FOCUSABLE));
      if (focusables.length === 0) return;
      const first = focusables[0];
      const last = focusables[focusables.length - 1];
      const active = document.activeElement;
      if (event.shiftKey && (active === first || !container.contains(active))) {
        event.preventDefault();
        last.focus();
      } else if (!event.shiftKey && active === last) {
        event.preventDefault();
        first.focus();
      }
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, [onClose]);

  const unchanged = picked === current;
  const blocked = patch.isPending || unchanged;

  function submit(event: FormEvent) {
    event.preventDefault();
    if (blocked) return;
    patch.mutate(
      { repositoryId: repository.id, body: { environment_override: picked } },
      { onSuccess: () => onClose() },
    );
  }

  return (
    <div className="fixed inset-0 z-50 flex items-start justify-center bg-ink/25 p-4">
      <div
        ref={containerRef}
        role="dialog"
        aria-modal="true"
        aria-labelledby="repo-environment-title"
        className="w-[420px] max-w-full rounded-[14px] border border-line bg-surface shadow-(--shadow-modal)"
        data-testid="environment-dialog"
      >
        <div className="flex items-center gap-2 border-b border-line px-4 py-3">
          <div className="min-w-0 flex-1">
            <h2 id="repo-environment-title" className="text-[15px] font-semibold">
              Environment
            </h2>
            <span className="block truncate font-mono text-[10.5px] text-muted">
              {`${repository.name} · ${project.name}`}
            </span>
          </div>
          <span aria-hidden="true" className="font-mono text-[11px] text-faint">
            esc
          </span>
        </div>
        <form className="flex flex-col gap-[12px] px-4 py-4" onSubmit={submit}>
          <Field
            id="environment-select"
            label="ENVIRONMENT"
            hint="what a chat prepares before its agent starts; auto uses the first declaration file it finds"
          >
            <Select
              id="environment-select"
              value={picked}
              onChange={(event) => setPicked(event.target.value as EnvironmentOverride)}
              className="font-ui"
              data-testid="environment-select"
            >
              {CHOICES.map((choice) => (
                <option key={choice.value} value={choice.value}>
                  {choice.label}
                </option>
              ))}
            </Select>
          </Field>
          {patch.isError ? <FormError error={patch.error} testid="environment-error" /> : null}
          <div className="flex justify-end gap-2 border-t border-line pt-3">
            <Button
              type="button"
              variant="secondary"
              onClick={onClose}
              data-testid="environment-cancel"
            >
              Cancel
            </Button>
            <Button
              type="submit"
              variant="primary"
              disabled={blocked}
              data-testid="environment-save"
              title={unchanged ? "nothing to change — the repository already says this" : undefined}
            >
              {patch.isPending ? "Saving…" : "Save"}
            </Button>
          </div>
        </form>
      </div>
    </div>
  );
}
