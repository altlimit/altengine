// The mailbox's route: every message to hello@ gets a reply.
export default {
  async fetch(request, env) {
    const m = await request.json();
    const from = m.from?.address ?? "";
    // Never answer an automatic sender: two auto-repliers would write to each other forever.
    if (/^(mailer-daemon|postmaster|no-?reply)@/i.test(from)) return new Response(null, { status: 204 });
    await env.mailbox.reply({ instance: env.MAILBOX }, m.id, {
      text: `Hello, world!\n\nThis reply came from the function your mailbox routes "${m.subject ?? ""}" to.\n`,
    });
    return new Response(null, { status: 204 });
  },
};
