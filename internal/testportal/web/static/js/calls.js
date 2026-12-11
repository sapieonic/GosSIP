// Call detail page of the test portal (docs/test-portal-design.md §2.3): its actions.
//
// The action forms (data-call-action) post with htmx and replace only #call-messages and
// #call-detail, so the browser audio (#audio, audio.js) keeps playing. A failed action
// answers 4xx or 5xx with the whole detail page, its error (the edge's answer, verbatim) in
// #call-messages; htmx 2 does not swap such answers by default, so this script lets them
// through for these forms only. An answer that is only the portal's error box (an expired
// form, an unknown call) is shown in #call-messages as it is.
//
// No inline script, no eval (CSP script-src 'self').
"use strict";

(function () {
  document.body.addEventListener("htmx:beforeSwap", (e) => {
    // detail.elt is the swap target; the form that sent the request is requestConfig.elt.
    const elt = e.detail.requestConfig && e.detail.requestConfig.elt;
    if (!(elt instanceof Element) || !elt.hasAttribute("data-call-action")) return;
    if (e.detail.xhr && e.detail.xhr.status >= 400) {
      e.detail.shouldSwap = true;
      e.detail.isError = false;
    }
    if (typeof e.detail.serverResponse === "string" && e.detail.serverResponse.indexOf('id="call-messages"') < 0) {
      e.detail.selectOverride = '[data-testid="error"]';
    }
  });
})();
