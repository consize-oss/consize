import { forwardToApi } from "@/lib/api-proxy";

// The browser reaches the API through the UI, so one address serves both and
// the session cookie never leaves it.
export const dynamic = "force-dynamic";

export {
  forwardToApi as GET,
  forwardToApi as HEAD,
  forwardToApi as POST,
  forwardToApi as PUT,
  forwardToApi as PATCH,
  forwardToApi as DELETE,
};
