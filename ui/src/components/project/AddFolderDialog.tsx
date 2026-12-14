/**
 * The project's add-FOLDER form (ADR-0096 § 3, L-D3), the local profile's twin of
 * `AddRepositoryDialog`: one text field for the path, the policy sentence the
 * binding records, and the server's own refusal printed inline.
 *
 * What it deliberately is not:
 * - **Not a file picker and not an upload.** The whole decision of L-D3 is that
 *   the folder stays where it is: `input[type=file]` would offer to read its
 *   contents into the browser, which is the thing the ADR forbids, and a picker
 *   a server-side path check has to re-litigate anyway would be theatre. A person
 *   types a path, the server says whether that path is bindable, and the answer is
 *   the server's sentence rather than a paraphrase of it (ALERT-K, the same
 *   treatment the repository form gives its `409`/`422`).
 * - **Not available on a team deployment.** The caller (the REPOSITORIES panel)
 *   only draws the opener when `/auth/providers` said `local: true`, and the route
 *   itself answers `422 local_folder_refused` regardless — the button being hidden
 *   is a courtesy, the refusal is the guard.
 * - **No branch, no credential, no URL field.** A folder has no remote to fetch,
 *   nothing to check out (its checkout state is the person's own working copy) and
 *   nobody to authenticate as.
 *
 * The policy is shown, not asked for: `os_user` is the only execution policy a
 * folder can carry (ADR-0096 § 2.2), so the form states what choosing the folder
 * means and sends that one value. Asking a person to pick between one option would
 * be a checkbox that lies about having a choice.
 */
import { useState, type FormEvent } from "react";
import { ApiError } from "../../api/client";
import { useAddRepository } from "../../api/queries";
import { Field, Input } from "../ds/Field";
import { Sheet } from "../ds/Sheet";
import { FormError } from "../Feedback";

export interface AddFolderDialogProps {
  open: boolean;
  onClose: () => void;
  projectId: string;
}

export function AddFolderDialog({ open, onClose, projectId }: AddFolderDialogProps) {
  if (!open) return null;
  return <AddFolderForm onClose={onClose} projectId={projectId} />;
}

/** The one execution policy a folder can be bound with, and the label ADR-0096
 * § 2.1 gives it. Both live here because this form is the only place a folder is
 * chosen through; the server refuses any other value. */
export const FOLDER_EXECUTION_POLICY = "os_user";
export const FOLDER_EXECUTION_POLICY_LABEL = "Runs as your OS user";

function AddFolderForm({ onClose, projectId }: Omit<AddFolderDialogProps, "open">) {
  const add = useAddRepository(projectId);
  const [path, setPath] = useState("");
  const [name, setName] = useState("");

  const trimmedPath = path.trim();
  const trimmedName = name.trim();

  const onSubmit = (event: FormEvent) => {
    event.preventDefault();
    if (!trimmedPath) return;
    add.mutate(
      {
        kind: "local_folder",
        path: trimmedPath,
        execution_policy: FOLDER_EXECUTION_POLICY,
        // Absent unless the person typed one: the server then records the folder
        // under its own base name, which is the name that matches what is on disk.
        ...(trimmedName ? { name: trimmedName } : {}),
      },
      {
        onSuccess: () => {
          setPath("");
          setName("");
          onClose();
        },
      },
    );
  };

  return (
    <Sheet
      onClose={onClose}
      closeOnBackdrop={false}
      labelledBy="add-folder-title"
      testid="add-folder-dialog"
      widthClassName="w-[520px]"
      panelClassName="p-0"
    >
      <div className="flex items-center gap-2 border-b border-line px-[24px] py-[16px] max-md:px-[16px]">
        <h2 id="add-folder-title" className="text-[16px] font-bold">
          Add a folder
        </h2>
        <span aria-hidden="true" className="ml-auto font-mono text-[11px] text-faint">
          esc
        </span>
      </div>
      <form onSubmit={onSubmit} className="space-y-3 px-[24px] py-[20px] max-md:px-[16px]">
        <p className="text-[12.5px] text-muted">
          The folder stays where it is: nothing is uploaded, nothing is cloned, and Communication
          never runs <code className="font-mono text-[12px]">commit</code>,{" "}
          <code className="font-mono text-[12px]">push</code>,{" "}
          <code className="font-mono text-[12px]">stash</code>,{" "}
          <code className="font-mono text-[12px]">reset</code> or{" "}
          <code className="font-mono text-[12px]">clean</code> against it.
        </p>
        <Field
          id="folder-path"
          label="Path on this machine"
          hint={
            <span className="font-mono text-[10.5px] text-faint">
              absolute, e.g. /home/you/code/app — the real path is what gets recorded
            </span>
          }
        >
          <Input
            id="folder-path"
            data-testid="folder-path"
            value={path}
            onChange={(event) => setPath(event.target.value)}
            placeholder="/home/you/code/app"
            autoComplete="off"
            spellCheck={false}
            required
          />
        </Field>
        <Field
          id="folder-name"
          label="Name (optional)"
          hint={
            <span className="font-mono text-[10.5px] text-faint">
              left empty, the folder is listed under its own base name
            </span>
          }
        >
          <Input
            id="folder-name"
            data-testid="folder-name"
            value={name}
            onChange={(event) => setName(event.target.value)}
            autoComplete="off"
          />
        </Field>
        <p className="text-[12.5px] text-muted" data-testid="folder-policy-line">
          <span className="font-semibold text-ink-2">{FOLDER_EXECUTION_POLICY_LABEL}</span> — the
          agent runs as the same user as Communication, with that user&rsquo;s access to your files.
          A folder with no version control has no checkpoint and no rollback: the undo is what you
          did not delete.
        </p>
        <div className="flex items-center gap-2 border-t border-line pt-3">
          <button
            className="ds-btn ds-btn--primary"
            type="submit"
            data-testid="folder-submit"
            disabled={add.isPending || !trimmedPath}
          >
            {add.isPending ? "Adding…" : "Add folder"}
          </button>
          <button
            type="button"
            className="ds-btn ds-btn--secondary"
            onClick={onClose}
            data-testid="folder-add-cancel"
          >
            Cancel
          </button>
        </div>
        {/* The 409 gets its own sentence because the generic alert quotes a
            constraint, and "this folder is already bound" is the one answer a
            person can act on: the row exists, the label is what they can change. */}
        {add.error instanceof ApiError && add.error.status === 409 ? (
          <p className="text-[12.5px] text-muted" data-testid="folder-add-conflict">
            That folder is already bound in this project. A folder binds once per project — the
            existing row is the one that stands.
          </p>
        ) : null}
        <FormError error={add.error} testid="folder-add-error" />
      </form>
    </Sheet>
  );
}
