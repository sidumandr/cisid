// ConnectForges offers to connect one's own account on each of forges by
// OAuth, coming back to next, and says why the last try failed, if it did.

import { connectURL } from "../lib/forges";
import { forgeName } from "../lib/format";
import { t } from "../lib/i18n";
import { ProviderMark } from "./Icon";

export function ConnectForges({ forges, next, problem }: { forges: string[]; next: string; problem?: string }) {
  return (
    <>
      {problem ? <p className="connect-problem" role="alert">{problem}</p> : null}
      {forges.length ? (
        <div className="providers">
          {forges.map((f) => (
            <a key={f} className="btn provider" href={connectURL(f, next)}>
              <ProviderMark provider={f} />
              <span>{t("Connect {forge}", { forge: forgeName(f) })}</span>
            </a>
          ))}
        </div>
      ) : null}
    </>
  );
}
