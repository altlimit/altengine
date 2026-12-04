// POST /job starts a container job that prints a greeting; GET /job?id=… reads its status and output.
const IMAGE = "busybox@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec";

export default {
  async fetch(request, env) {
    const t = { instance: env.CONTAINER };
    if (request.method === "POST") {
      const job = await env.container.run(t, { image: IMAGE, cmd: ["echo", "Hello, world from a container job"], size: "small", timeout_ms: 60000 });
      return Response.json({ job });
    }
    const id = new URL(request.url).searchParams.get("id");
    if (!id) return Response.json({ error: "id is required" }, { status: 400 });
    const job = await env.container.get(t, id);
    const logs = await env.container.logs(t, id);
    return Response.json({ job, lines: logs.lines ?? [] });
  },
};
