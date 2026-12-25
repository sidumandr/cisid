// Connecting one's own account on a forge, from the account page or from
// the dialog that connects a repository.

import { N_ } from "./i18n";

// CONNECT_PROBLEMS explain why connecting by OAuth came back with ?connect=.
export const CONNECT_PROBLEMS: Record<string, string> = {
  failed: N_("Connecting did not work. Try again, or connect with a token."),
  denied: N_("The forge did not give access, so nothing was connected."),
  unavailable: N_("Connecting by OAuth is not set up for this forge here: connect with a token."),
  expired: N_("That took too long, or started in another tab. Try again."),
};

// connectURL starts connecting an account by OAuth, coming back to next.
export const connectURL = (forge: string, next: string) => `/auth/${forge}/connect?next=${encodeURIComponent(next)}`;
