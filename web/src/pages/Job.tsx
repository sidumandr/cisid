// Job shows one job: where it stands, its facts, its steps as a strip to
// pick from, the picked step's live log and, once it is done, its
// artifacts. The log follows the running step until a step is picked.

import { useCallback, useEffect, useRef, useState, type CSSProperties, type ReactNode } from "react";
import { Link, useNavigate, useParams } from "react-router";

import { getJSON, request } from "../lib/api";
import { openDialog } from "../lib/dialog";
import {
  FINISHED, byteSize, finding, fmtDuration, matrixLabel, repoPath, seconds, shortSHA, stamp, stateWord, stepStates,
  stepTime, stripANSI, trigger,
} from "../lib/format";
import { t } from "../lib/i18n";
import type { Artifact, Job as JobT, JobLog } from "../lib/types";
import { useTitle } from "../lib/useTitle";
import { Icon } from "../ui/Icon";
import { CopyButton, Dash, ErrorNote, Fact, Header, Pill } from "../ui/parts";

// pickDefault chooses the step a reader most likely wants: the running
// one, the one that failed, else the last.
function pickDefault(j: JobT): number | null {
  const n = (j.steps || []).length;
  if (n === 0) return null;
  if (j.status === "running") {
    const states = stepStates(j);
    for (let i = states.length - 1; i >= 0; i--) if (states[i]!.state === "running") return i;
    return j.step_results ? Math.max(0, states.findLastIndex((s) => s.state === "passed")) : j.current_step ?? 0;
  }
  if (j.failed_step !== undefined && j.failed_step !== null) return j.failed_step;
  return n - 1;
}

// How many lines a block of a log holds before the next one starts.
const BLOCK_LINES = 500;

interface StepLog {
  pre: HTMLPreElement;
  // The block output is added to, and how many lines it holds so far.
  block: HTMLElement | null;
  lines: number;
  // Whether the end is kept in view, until the reader scrolls up.
  follow: boolean;
  top: number;
}

// Logs keeps one <pre> per step and appends output as text nodes, so a long
// log costs no re-rendering; the selected one is shown in the pane. Output
// is added a batch at a time, in blocks the browser only lays out when they
// come into view (.log-block): a log of a few hundred thousand lines would
// freeze the page otherwise.
class Logs {
  private steps = new Map<number, StepLog>();
  private waiting: JobLog[] = [];
  private timer: ReturnType<typeof setTimeout> | undefined;

  private step(step: number): StepLog {
    let s = this.steps.get(step);
    if (!s) {
      const pre = document.createElement("pre");
      pre.tabIndex = 0;
      const made: StepLog = { pre, block: null, lines: 0, follow: true, top: 0 };
      pre.addEventListener("scroll", () => {
        const atEnd = pre.scrollTop + pre.clientHeight >= pre.scrollHeight - 4;
        // Only going up lets go of the end: it also moves away by itself
        // when output is added or a block turns out taller than expected.
        if (atEnd) made.follow = true;
        else if (pre.scrollTop < made.top) made.follow = false;
        made.top = pre.scrollTop;
      });
      s = made;
      this.steps.set(step, s);
    }
    return s;
  }
  // show puts a step's log in box, at its end if that is being followed.
  show(step: number, box: HTMLElement) {
    const s = this.step(step);
    if (s.pre.parentElement === box) return;
    box.replaceChildren(s.pre);
    s.pre.scrollTop = s.follow ? s.pre.scrollHeight : s.top;
  }
  has(step: number) {
    return Boolean(this.steps.get(step)?.pre.childNodes.length);
  }
  // add queues a chunk; added is called with a batch once it is in place.
  add(l: JobLog, added: (batch: JobLog[]) => void) {
    this.waiting.push(l);
    this.timer ??= setTimeout(() => {
      this.timer = undefined;
      const batch = this.waiting;
      this.waiting = [];
      this.append(batch);
      added(batch);
    }, 60);
  }
  stop() {
    clearTimeout(this.timer);
  }
  private append(batch: JobLog[]) {
    const changed = new Set<StepLog>();
    for (const l of batch) {
      const s = this.step(l.step);
      this.write(s, l);
      changed.add(s);
    }
    for (const s of changed) if (s.follow && s.pre.isConnected) s.pre.scrollTop = s.pre.scrollHeight;
  }
  private write(s: StepLog, l: JobLog) {
    const text = stripANSI(l.data);
    if (!s.block) {
      s.block = document.createElement("div");
      s.block.className = "log-block";
      s.lines = 0;
      s.pre.append(s.block);
    }
    if (l.stream === "stderr") {
      const span = document.createElement("span");
      span.className = "err";
      span.textContent = text;
      s.block.append(span);
    } else {
      s.block.append(document.createTextNode(text));
    }
    for (let i = text.indexOf("\n"); i >= 0; i = text.indexOf("\n", i + 1)) s.lines++;
    // Its height until it is first seen; a block ends where a line does.
    s.block.style.containIntrinsicBlockSize = `auto ${s.lines}lh`;
    if (s.lines >= BLOCK_LINES && text.endsWith("\n")) s.block = null;
  }
}

export function Job() {
  const id = Number(useParams().id);
  useTitle(t("Job #{id}", { id }));
  const navigate = useNavigate();
  const [job, setJob] = useState<JobT | null>(null);
  const [failure, setFailure] = useState<string | null>(null);
  const [picked, setPicked] = useState<number | null>(null); // null follows the default
  const [now, setNow] = useState(Date.now());
  const [busy, setBusy] = useState(false);
  const [artifacts, setArtifacts] = useState<Artifact[]>([]);
  const [logVersion, setLogVersion] = useState(0);
  const logs = useRef(new Logs());
  const logBox = useRef<HTMLDivElement>(null);

  // Load the job first: if reading needs a token, this signs the browser
  // in, and the stream, which cannot send one itself, then gets through.
  useEffect(() => {
    let es: EventSource | null = null;
    let stopped = false;
    const shown = new Logs();
    logs.current = shown;
    setJob(null);
    setFailure(null);
    setPicked(null);
    setArtifacts([]);
    getJSON<JobT>(`/api/jobs/${id}`)
      .then((j) => {
        if (stopped) return;
        setJob(j);
        // The stream sends the job, its logs, and the job again once it has
        // finished, then ends. Only that last status closes it: the first
        // one of a finished job comes before its logs.
        let statuses = 0;
        es = new EventSource(`/api/jobs/${id}/logs/stream`);
        es.addEventListener("status", (e) => {
          const next = JSON.parse((e as MessageEvent).data) as JobT;
          statuses++;
          setJob((prev) => ({ ...prev, ...next }));
          if (FINISHED.has(next.status) && statuses > 1) es?.close();
        });
        es.addEventListener("log", (e) => {
          const l = JSON.parse((e as MessageEvent).data) as JobLog;
          shown.add(l, (batch) => {
            const step = Math.max(...batch.map((c) => c.step));
            setJob((prev) => {
              if (!prev || prev.status !== "running") return prev;
              if (prev.step_results) {
                // Output means the step started, even before the stream says so.
                const started = new Set(batch.map((c) => c.step).filter((i) => prev.step_results![i]?.state === "pending"));
                if (!started.size) return prev;
                return { ...prev, step_results: prev.step_results.map((r, i) => (started.has(i) ? { ...r, state: "running" } : r)) };
              }
              return (prev.current_step ?? -1) < step ? { ...prev, current_step: step } : prev;
            });
            setLogVersion((v) => v + 1);
          });
        });
      })
      .catch((err) => {
        if (!stopped) setFailure(err instanceof Error ? err.message : String(err));
      });
    return () => {
      stopped = true;
      es?.close();
      shown.stop();
    };
  }, [id]);

  // The clocks of a job still going move on every second.
  useEffect(() => {
    if (!job || FINISHED.has(job.status)) return;
    const timer = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(timer);
  }, [job]);

  // Once finished, the files the build kept are listed.
  const finished = job ? FINISHED.has(job.status) : false;
  useEffect(() => {
    if (!finished) return;
    getJSON<Artifact[]>(`/api/jobs/${id}/artifacts`).then(setArtifacts).catch(() => setArtifacts([]));
  }, [id, finished]);

  const states = job ? stepStates(job) : [];
  const selected = job ? (picked !== null && picked < states.length ? picked : pickDefault(job)) : null;

  // Show the selected step's log in the pane.
  useEffect(() => {
    const box = logBox.current;
    if (!box || selected === null || !logs.current.has(selected)) return;
    logs.current.show(selected, box);
  }, [selected, logVersion]);

  const act = useCallback(async (url: string, openResult: boolean) => {
    setBusy(true);
    try {
      const result = await request<JobT>("POST", url, { token: true });
      if (result && openResult) navigate("/jobs/" + result.id);
      // The API leaves out fields that are false, such as needs_approval.
      else if (result) setJob((prev) => ({ ...prev, needs_approval: false, ...result }));
    } catch (err) {
      await openDialog({ title: t("That did not work"), text: err instanceof Error ? err.message : String(err), submit: t("Close"), cancel: false });
    } finally {
      setBusy(false);
    }
  }, [navigate]);

  if (failure) {
    return (
      <>
        <Header title={<span>{t("Job")} <span className="num">#{id}</span></span>} />
        <ErrorNote text={t("Couldn't load this job: {reason}", { reason: failure })} onRetry={() => navigate(0)} />
      </>
    );
  }
  if (!job) {
    return <Header title={<span>{t("Job")} <span className="num">#{id}</span></span>} lede={t("Loading job")} />;
  }

  const actions = FINISHED.has(job.status)
    ? [<button key="rerun" className="btn primary" type="button" disabled={busy} onClick={() => act(`/api/jobs/${job.id}/rerun`, true)}>{t("Rerun")}</button>]
    : [<button key="cancel" className="btn" type="button" disabled={busy} onClick={() => act(`/api/jobs/${job.id}/cancel`, false)}>{t("Cancel")}</button>];
  if (job.needs_approval && job.status === "pending") {
    actions.unshift(<button key="approve" className="btn primary" type="button" disabled={busy}
      onClick={() => act(`/api/jobs/${job.id}/approve`, false)}>{t("Approve")}</button>);
  }
  const errorAfter = job.status === "failed" && job.error && job.failed_step !== undefined && job.failed_step !== null ? ` ${job.error}` : "";

  const facts: [string, ReactNode][] = [
    [t("Trigger"), trigger(job)],
    [t("Commit"), <><span className="num">{shortSHA(job.commit_sha)}</span><CopyButton text={job.commit_sha} label={t("Copy the commit SHA")} /></>],
    [t("Agent"), job.agent || <Dash />],
    [t("Started"), job.started_at ? <span className="num" title={job.started_at}>{stamp(job.started_at)}</span> : <Dash />],
    [t("Duration"), job.started_at ? <span className="num">{fmtDuration(seconds(job, now))}</span> : <Dash />],
  ];
  if (job.matrix) facts.splice(1, 0, [t("Matrix"), matrixLabel(job.matrix)]);

  const state = selected !== null ? states[selected] : undefined;
  let logNote: string | null = null;
  if (selected === null) {
    logNote = job.logs_expired_at
      ? t("Logs were deleted on {date} after the retention period.", { date: stamp(job.logs_expired_at) })
      : FINISHED.has(job.status) ? t("No step ran, so there is no output.") : t("The log starts when an agent picks the job up.");
  } else if (!logs.current.has(selected)) {
    if (job.logs_expired_at) logNote = t("Logs were deleted on {date} after the retention period.", { date: stamp(job.logs_expired_at) });
    else logNote = state && (state.state === "queued" || state.state === "running") ? t("No output yet.") : t("This step wrote no output.");
  }
  const total = artifacts.reduce((n, a) => n + a.size, 0);

  return (
    <>
      <Header
        crumbs={<><Link to="/jobs">{t("Jobs")}</Link><span aria-hidden="true">/</span><Link to={repoPath(job.repo)}>{job.repo}</Link></>}
        title={<><span>{job.repo}</span><span className="num">#{job.id}</span><Pill status={job.status} /></>}
        lede={<p className="lede">{finding(job, now)}{errorAfter}</p>}
        actions={actions}
      />
      <dl className="facts" style={{ "--n": facts.length } as CSSProperties}>
        {facts.map(([name, value]) => <Fact key={name} name={name}>{value}</Fact>)}
      </dl>
      <div className="strip big" role="group" aria-label={t("Steps")}>
        {states.map((s, i) => {
          const took = stepTime(s.result);
          return (
            <button key={i} className="seg" type="button" data-state={s.state} aria-pressed={i === selected} onClick={() => setPicked(i)}>
              <span className="seg-bar" />
              <span className="seg-name">
                <span>{s.name}</span>
                <span className="seg-state">{stateWord(s.state)}</span>
                {took !== null ? <span className="seg-time num">{fmtDuration(took)}</span> : null}
              </span>
            </button>
          );
        })}
      </div>
      <section className="logs" aria-label={t("Log")}>
        <div className="logs-head">
          <div className="stack">
            <h2>{selected === null ? t("Log") : (job.steps || [])[selected] || t("step {n}", { n: selected })}</h2>
            <span className="muted small">{state ? stateWord(state.state) : ""}</span>
          </div>
        </div>
        {logNote ? <p className="logs-note">{logNote}</p> : <div ref={logBox} />}
      </section>
      {artifacts.length ? (
        <section className="artifacts" aria-label={t("Artifacts")}>
          <div className="section-head">
            <h2>{t("Artifacts")}</h2>
            <span className="muted small num">{artifacts.length === 1 ? t("{n} file, {size}", { n: 1, size: byteSize(total) }) : t("{n} files, {size}", { n: artifacts.length, size: byteSize(total) })}</span>
          </div>
          <ul className="artifact-list">
            {artifacts.map((a) => (
              <li key={a.name}>
                <a href={`/api/jobs/${id}/artifacts/${a.name.split("/").map(encodeURIComponent).join("/")}`} download={a.name.split("/").pop()}>
                  <Icon name="download" size={14} /><span className="artifact-name">{a.name}</span>
                </a>
                <span className="num muted">{byteSize(a.size)}</span>
              </li>
            ))}
          </ul>
        </section>
      ) : null}
    </>
  );
}
