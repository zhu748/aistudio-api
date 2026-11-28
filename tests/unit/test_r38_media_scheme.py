"""The media concurrency selector inspects the scheme, not the media payload."""

import pytest

from aistudio_api.application.media_session import has_remote_media


@pytest.mark.parametrize(
    ("url", "remote"),
    [
        ("http://", True),  # Classification only; no host validation here.
        ("\t\u00a0\u2003HtTpS://fixture.invalid/path\n", True),
        ("\x1cHTTP://fixture.invalid", True),
        ("httpſ://fixture.invalid", False),  # Unicode IGNORECASE would match long s.
        ("\u200bhttps://fixture.invalid", False),
        ("x https://fixture.invalid", False),
        ("https:/fixture.invalid", False),
        (" \t\u2028", False),
        ("", False),
    ],
)
def test_only_a_leading_ascii_http_scheme_selects_remote_conversion(url, remote):
    assert has_remote_media([{"image_url": url}]) is remote


def test_only_the_selected_media_field_controls_conversion():
    url = "https://fixture.invalid/image"
    for block in (
        {"type": "input_image", "image_url": url},
        {"type": "image_url", "image_url": {"url": url}},
        {"type": "image", "source": {"type": "url", "url": url}},
        {"image_url": None, "source": {"type": "url", "url": url}},
        {"image_url": url, "source": {"type": "base64", "url": None}},
        {"image_url": {"url": url}, "source": "invalid"},
    ):
        assert has_remote_media([None, {"type": "text", "text": url}, block])

    # A URL-typed source replaces image_url even when its own URL is unusable.
    for source in (
        {"type": "url"},
        {"type": "url", "url": None},
        {"type": "url", "url": {"url": url}},
        {"type": "url", "url": "data:image/png;base64,YQ=="},
    ):
        assert not has_remote_media([{"image_url": url, "source": source}])
    assert not has_remote_media(
        [
            None,
            {"image_url": {"url": None}},
            {"image_url": 1},
            {"source": {"type": "URL", "url": url}},
            {"url": url, "file_url": url},
            {"type": "text", "text": url},
        ]
    )


def test_long_inline_url_is_not_normalized_just_to_classify_its_scheme():
    class Payload(str):
        def strip(self, chars=None):
            pytest.fail("stripped the complete inline data URL")

        def lower(self):
            pytest.fail("lowercased the complete inline data URL")

    url = Payload(" \u2003data:image/png;base64," + "QUJD" * 65536 + "\n")
    assert not has_remote_media([{"image_url": {"url": url}}])
