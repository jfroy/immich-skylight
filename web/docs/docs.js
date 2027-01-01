// Swagger UI bootstrap. Loaded from the same origin (no CDN, no inline
// script). Authorization entered in the "Authorize" dialog stays in page
// memory: persistAuthorization is false and nothing is written to storage.
window.addEventListener("load", function () {
  window.ui = SwaggerUIBundle({
    // Resolve against origin+path: never propagate URL userinfo to fetch().
    url: window.location.origin + window.location.pathname.replace(/[^/]*$/, "") + "openapi.json",
    dom_id: "#swagger-ui",
    deepLinking: false,
    persistAuthorization: false,
    tryItOutEnabled: false,
    displayRequestDuration: true,
    validatorUrl: null,
    withCredentials: false,
    // Mutations need an Idempotency-Key header; generate a fresh one for
    // every "Try it out" execution unless the operator typed one.
    requestInterceptor: function (req) {
      var method = (req.method || "GET").toUpperCase();
      if (method !== "GET" && req.headers && !req.headers["Idempotency-Key"]) {
        var a = new Uint8Array(16);
        window.crypto.getRandomValues(a);
        req.headers["Idempotency-Key"] = "ui-" + Array.from(a, function (b) {
          return ("0" + b.toString(16)).slice(-2);
        }).join("");
      }
      return req;
    },
  });
});
