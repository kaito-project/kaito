# Copyright (c) KAITO authors.
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import pytest
from parser import parse_section


@pytest.mark.parametrize(
    "field, value, extra",
    [
        pytest.param(
            "gradient_checkpointing_kwargs",
            {"use_reentrant": False},
            {},
            id="gradient_checkpointing_kwargs",
        ),
        pytest.param(
            "lr_scheduler_kwargs",
            {"min_lr": 1e-6},
            {"lr_scheduler_type": "cosine_with_min_lr"},
            id="lr_scheduler_kwargs",
        ),
    ],
)
def test_training_arguments_dict_fields_are_passed_through(
    tmp_path, field, value, extra
):
    # bf16 defaults on in SFTConfig and is rejected on CPU-only runners
    config = {"output_dir": str(tmp_path), "bf16": False, field: value, **extra}

    args = parse_section("TrainingArguments", config)

    assert getattr(args, field) == value


def test_empty_dict_field_keeps_its_default():
    args = parse_section("LoraConfig", {"loftq_config": {}})

    assert args.loftq_config == {}
