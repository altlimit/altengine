"""``put``, ``get`` and ``delete`` return only ids, documents or a count, so what
they were billed goes to ``on_usage``."""

import asyncio

import httpx

from altengine import AltEngine, AsyncAltEngine

USAGE = {"queries": 0, "reads": 2, "rows_written": 7}


def respond(body):
    return httpx.MockTransport(lambda request: httpx.Response(200, json=body))


BODY = {"ids": ["a"], "documents": [{"id": "a"}], "deleted": 1, "usage": USAGE}


def test_on_usage():
    seen = []
    with AltEngine(api_key="k", client=httpx.Client(transport=respond(BODY))) as ae:
        idx = ae.search("s").index("i")
        assert idx.put([{"id": "a"}], on_usage=seen.append) == ["a"]
        assert idx.get(["a", "b"], on_usage=seen.append) == [{"id": "a"}, None]
        assert idx.delete(["a"], on_usage=seen.append) == 1
        assert idx.put([{"id": "a"}]) == ["a"]
    assert seen == [USAGE] * 3


def test_on_usage_async():
    async def run():
        seen = []
        async with AsyncAltEngine(api_key="k", client=httpx.AsyncClient(transport=respond(BODY))) as ae:
            idx = ae.search("s").index("i")
            assert await idx.put([{"id": "a"}], on_usage=seen.append) == ["a"]
            assert await idx.get("a", on_usage=seen.append) == {"id": "a"}
            assert await idx.delete(["a"], on_usage=seen.append) == 1
        return seen

    assert asyncio.run(run()) == [USAGE] * 3
