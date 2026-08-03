from __future__ import annotations

import unittest

from errors import FatalError
from tool_spec import Param, Tool


class TestSchemaValidation(unittest.TestCase):
    def make_schema_tool(self, schema: dict) -> Tool:
        return Tool(
            name="schema_tool",
            description="schema validation fixture",
            input_schema=schema,
            handler=lambda args: "ok",
        )

    def assert_parameter_error(self, tool: Tool, args: dict) -> None:
        with self.assertRaises(FatalError) as raised:
            tool.validate_args(args)
        self.assertEqual(raised.exception.error_type, "parameter_error")

    def test_type_array_accepts_any_declared_json_type(self):
        tool = self.make_schema_tool(
            {
                "type": "object",
                "properties": {
                    "value": {"type": ["string", "null"]},
                },
                "required": ["value"],
            }
        )

        self.assertEqual(tool.validate_args({"value": "text"})["value"], "text")
        self.assertIsNone(tool.validate_args({"value": None})["value"])
        self.assert_parameter_error(tool, {"value": 42})

    def test_enum_is_checked_in_nested_properties_and_array_items(self):
        tool = self.make_schema_tool(
            {
                "type": "object",
                "properties": {
                    "mode": {"type": "string", "enum": ["fast", "safe"]},
                    "jobs": {
                        "type": "array",
                        "items": {
                            "type": "object",
                            "properties": {
                                "kind": {
                                    "type": ["string", "null"],
                                    "enum": ["build", None],
                                },
                            },
                            "required": ["kind"],
                        },
                    },
                },
                "required": ["mode", "jobs"],
            }
        )
        valid = {"mode": "fast", "jobs": [{"kind": "build"}, {"kind": None}]}

        self.assertEqual(tool.validate_args(valid), valid)
        self.assert_parameter_error(
            tool,
            {"mode": "debug", "jobs": [{"kind": "build"}]},
        )
        self.assert_parameter_error(
            tool,
            {"mode": "fast", "jobs": [{"kind": "deploy"}]},
        )

    def test_enum_uses_json_value_equality(self):
        tool = self.make_schema_tool(
            {
                "type": "object",
                "properties": {"value": {"enum": [1]}},
                "required": ["value"],
            }
        )

        self.assertEqual(tool.validate_args({"value": 1})["value"], 1)
        self.assert_parameter_error(tool, {"value": True})

    def test_required_default_and_additional_properties_are_preserved(self):
        tool = self.make_schema_tool(
            {
                "type": "object",
                "properties": {
                    "name": {"type": "string"},
                    "limit": {"type": "integer", "default": 3},
                },
                "required": ["name"],
                "additionalProperties": False,
            }
        )

        self.assertEqual(
            tool.validate_args({"name": "demo"}),
            {"name": "demo", "limit": 3},
        )
        self.assert_parameter_error(tool, {})
        self.assert_parameter_error(tool, {"name": "demo", "extra": True})

    def test_param_validation_keeps_legacy_defaults_and_extra_arguments(self):
        tool = Tool(
            name="param_tool",
            description="Param validation fixture",
            params=[
                Param(name="name", type="string"),
                Param(name="verbose", type="boolean", required=False, default=False),
            ],
            handler=lambda args: "ok",
        )

        self.assertEqual(
            tool.validate_args({"name": "demo", "extra": 1}),
            {"name": "demo", "verbose": False, "extra": 1},
        )
        self.assert_parameter_error(tool, {"name": 1})


if __name__ == "__main__":
    unittest.main()
