// Actions more than one screen offers.

import { createElement } from "react";

import { ConnectForges } from "../ui/ConnectForges";
import { APIError, request } from "./api";
import { openDialog } from "./dialog";
import { forgeName, repoKeyRe, repoURL } from "./format";
import { t } from "./i18n";
import type { Connected, ForgesInfo, Job, Reachable, RepositoryInfo } from "./types";

// runBuild builds the head of a branch now and returns the new job, or
// null when the dialog was dismissed.
export async function runBuild(repo: string, known: string[] = []): Promise<Job | null> {
  const done = await openDialog<Job | null>({
    title: t("Run a build"),
    text: t("Builds the latest commit of a branch, as a push would."),
    fields: [
      { name: "repo", label: t("Repository"), value: repo, placeholder: "owner/name", suggestions: known.map((k) => ({ value: k })),
        hint: t("On GitHub owner/name; elsewhere prefix the forge, as in gitea:owner/name or gitlab:group/project.") },
      { name: "branch", label: t("Branch"), hint: t("Empty builds the repository's default branch.") },
    ],
    submit: t("Run build"),
    onSubmit: async (v) => {
      const name = (v.repo ?? "").trim();
      if (!repoKeyRe.test(name)) throw new Error(t("Write the repository as owner/name, or forge:owner/name."));
      const queued = await request<Job>("POST", `/api/repos/${repoURL(name)}/builds`,
        { body: { branch: (v.branch ?? "").trim() }, token: true });
      if (!queued) throw new Error(t("A build needs a maintainer: sign in or use a token."));
      return queued;
    },
  });
  return done?.result ?? null;
}

export const knownRepos = (jobs: Job[]) => [...new Set(jobs.map((j) => j.repo))].sort();

// STARTER is a first .cisid.yml to commit, for a repository without one.
export const STARTER = `steps:
  - name: hello
    image: alpine:3.22
    commands:
      - echo "Hello from cisid"
      - ls -la`;

// forgeOf names the forge of a repository key: GitHub when it has no prefix.
export const forgeOf = (repo: string) => (/^([a-z]+):/.exec(repo)?.[1] ?? "github");

// CONNECT_REPO is the address that opens connectRepo's dialog, for coming
// back to it from a forge.
export const CONNECT_REPO = "/repos?add=1";

// connectRepo asks which repository to connect and how cisid hears of its
// commits, connects it, and then tells what is left to do: a pipeline to
// commit, a webhook to add. It returns the repository, or null. The
// repositories to pick from are those the user's forge accounts reach; who
// has connected none can do it from here. problem says why that failed.
export async function connectRepo(problem?: string): Promise<Connected | null> {
  let reachable: Reachable = { repositories: [], unlisted: [] };
  try {
    reachable = (await request<Reachable>("GET", "/api/forges/repositories", { token: true })) ?? reachable;
  } catch {
    // Picking from a list is a help; typing the name still works.
  }
  const [info, already] = await Promise.all([
    // A token, not a user, has no accounts to connect.
    request<ForgesInfo>("GET", "/api/me/forges").catch(() => null),
    request<RepositoryInfo[]>("GET", "/api/repos").catch(() => null),
  ]);
  const have = new Set((already ?? []).map((r) => r.repo));
  const picks = reachable.repositories.filter((r) => !have.has(r.repo))
    .map((r) => ({ value: r.repo, note: r.private ? t("private") : undefined }));
  const own = new Set((info?.accounts ?? []).map((a) => a.forge));
  const connectable = new Set((info?.enabled ? info.forges : []).map((f) => f.forge).filter((f) => !own.has(f)));
  const buttons = own.size ? [] : (info?.enabled ? info.forges : []).filter((f) => f.oauth).map((f) => f.forge);
  const silent = reachable.unlisted.filter((f) => own.has(f)).map(forgeName);

  let text = t("Write the repository. cisid then builds it as new commits arrive.");
  if (silent.length) text = t("{forge} did not list your repositories just now. Write the repository, or try again later.", { forge: silent.join(", ") });
  else if (picks.length) text = t("Pick one of your repositories, or write another. cisid then builds it as new commits arrive.");
  else if (buttons.length) text = t("Connect your account to pick from your repositories, private ones too, or write a public one below.");
  else if (connectable.size && !own.size) text += " " + t("Connect your account on the Account page to pick from your repositories, private ones too.");

  const done = await openDialog<Connected | null>({
    title: t("Connect a repository"),
    text,
    extra: createElement(ConnectForges, { forges: buttons, next: CONNECT_REPO, problem }),
    fields: [
      { name: "repo", label: t("Repository"), placeholder: picks.length ? t("Pick a repository") : "owner/name", suggestions: picks,
        hint: t("On GitHub owner/name; elsewhere prefix the forge, as in gitea:owner/name or gitlab:group/project.") },
      { name: "how", label: t("New commits"), options: [
        { value: "poll", label: t("Poll the default branch") },
        { value: "webhook", label: t("A webhook from the forge") },
      ], hint: t("Polling checks for new commits regularly and works anywhere, even on your own computer. A webhook tells cisid at once, but needs a server the forge can reach.") },
    ],
    submit: t("Connect"),
    onSubmit: async (v) => {
      const repo = (v.repo ?? "").trim();
      if (!repo) throw new Error(picks.length ? t("Pick a repository.") : t("Write the repository as owner/name, or forge:owner/name."));
      if (!repoKeyRe.test(repo)) throw new Error(t("Write the repository as owner/name, or forge:owner/name."));
      let made: Connected | null;
      try {
        made = await request<Connected>("POST", "/api/repos", { body: { repo, poll: v.how !== "webhook" }, token: true });
      } catch (err) {
        const forge = forgeOf(repo);
        if (!(err instanceof APIError) || err.status !== 404 || !connectable.has(forge)) throw err;
        throw new Error(buttons.includes(forge)
          ? t("There is no {repo}, or it is private. For a private one, connect your {forge} account with the button above.", { repo, forge: forgeName(forge) })
          : t("There is no {repo}, or it is private. For a private one, connect your {forge} account on the Account page.", { repo, forge: forgeName(forge) }));
      }
      if (!made) throw new Error(t("Connecting a repository needs a maintainer."));
      return made;
    },
  });
  const made = done?.result ?? null;
  if (!made) return null;
  if (!made.has_pipeline) {
    await openDialog({
      title: t("Add a pipeline"),
      text: t("{repo} has no .cisid.yml on {branch} yet, so nothing builds. Commit one like this to the root of the repository, then edit its steps:",
        { repo: made.repo, branch: made.default_branch }),
      extra: createElement("pre", { className: "snippet" }, STARTER),
      submit: t("Copy"),
      cancel: t("Later"),
      onSubmit: async () => {
        await navigator.clipboard.writeText(STARTER).catch(() => {
          throw new Error(t("Couldn't copy. Select the text above and copy it."));
        });
      },
    });
  }
  if (!made.polled) {
    const url = `${location.origin}/webhooks/${forgeOf(made.repo)}`;
    await openDialog({
      title: t("Add the webhook"),
      text: t("In the repository's settings on its forge, add a webhook to {url}, with content type application/json, the server's webhook secret for the forge, and push and pull request events.", { url }),
      submit: t("Done"),
      cancel: false,
    });
  }
  return made;
}
