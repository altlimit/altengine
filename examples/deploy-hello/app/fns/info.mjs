// GET /info: the app's mailbox address, for the page to show.
export default {
  async fetch(request, env) {
    const { addresses } = await env.mailbox.listAddresses({ instance: env.MAILBOX }, { limit: 10 });
    return Response.json({ addresses: addresses.map((a) => a.address) });
  },
};
