// GET /container: what the app's container service answers. The first call wakes it, and it
// answers 503 with Retry-After until it is up; the page retries.
export default {
  async fetch(request, env) {
    const res = await env.container.request({ instance: env.CONTAINER }, "hello", new Request("https://hello.invalid/"));
    return new Response(await res.text(), {
      status: res.status,
      headers: { "content-type": "text/plain; charset=utf-8", "retry-after": res.headers.get("retry-after") ?? "" },
    });
  },
};
