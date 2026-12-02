import pytest

from backend.tests.support.contract import _go_test_client
from backend.tests.support.fake_upstream import FakeUpstreamServer


@pytest.fixture()
def fake_upstream():
    with FakeUpstreamServer() as server:
        yield server


@pytest.fixture()
def live_upstream(fake_upstream):
    yield fake_upstream


@pytest.fixture()
def client(tmp_path, fake_upstream):
    with _go_test_client(tmp_path, upstream_base_url=fake_upstream.base_url) as go_client:
        yield go_client
