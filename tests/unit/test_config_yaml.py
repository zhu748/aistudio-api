"""Config merges preserve the reader's typed keys, overrides, and aliases."""

import pytest
import yaml

from aistudio_api.config_yaml import load_config_yaml


@pytest.mark.parametrize("sources, expected", [("*a, *b", "first"), ("*b, *a", "last")])
def test_merge_keeps_source_order_and_alias_identity(sources, expected):
    doc = load_config_yaml(
        f"""\
shared: &names [spruce, juniper]
a: &a {{long_field: first, x: first, names: *names}}
b: &b {{long_field: last, x: last, names: [cedar]}}
mid: &mid {{<<: [{sources}, *a], note: sample}}
out: {{before: before, <<: {{<<: *mid}}, after: after}}
alias: *mid
"""
    )
    assert doc["out"]["long_field"] == doc["out"]["x"] == expected
    assert list(doc["out"]) == ["long_field", "x", "names", "note", "before", "after"]
    assert doc["alias"] is doc["mid"]
    assert doc["shared"] is doc["a"]["names"]
    source = doc["a"] if expected == "first" else doc["b"]
    assert doc["out"]["names"] is doc["mid"]["names"] is source["names"]


def test_merge_preserves_typed_key_identity_explicit_duplicates_and_order():
    doc = load_config_yaml("""\
a: &a {1: int, yes: first, '1': str-first, x: first, long_field: first}
b: &b {true: later, 01: later-int, '1': str-later, x: later, long_field: later}
out: {x: before, <<: [*a, *b], long_field: after, x: last, '<<': literal}
""")
    # True and 1 designate the same dict entry; '1' is distinct. Retain the
    # first inserted key's type and position, not just the winning value.
    result = doc["out"]
    first_key = next(iter(result))
    assert first_key is True
    assert list(result.items()) == [
        (True, "first"),
        ("1", "str-first"),
        ("x", "last"),
        ("long_field", "after"),
        ("<<", "literal"),
    ]


@pytest.mark.parametrize("source", ["28", "[{alpha: first}, 28]"])
def test_invalid_merge_shape_still_raises_constructor_error(source):
    with pytest.raises(yaml.constructor.ConstructorError):
        load_config_yaml(f"network: {{<<: {source}}}")
