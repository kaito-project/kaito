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

"""Build-time, no-GPU compatibility checks for the installed CUDA 13 stack.

This exercises LMCache's actual OTel adapters (including their private reader
hook), not mock equivalents. GPU inference/KV transfers still need GPU CI.
"""

import inspect
import logging
from importlib import import_module
from importlib.metadata import PackageNotFoundError, distribution, version
from pathlib import Path


def check_runai_streamer():
    """Fail the image build if vLLM would fall back to cloning every tensor."""
    for package in ("runai-model-streamer", "runai-model-streamer-azure"):
        installed = version(package)
        if installed != "0.17.1":
            raise AssertionError(f"Expected {package}==0.17.1, found {installed}")

    streamer = import_module(
        "runai_model_streamer.safetensors_streamer.safetensors_streamer"
    ).SafetensorsStreamer
    if "owned" not in inspect.signature(streamer.stream_files).parameters:
        raise AssertionError(
            "RunAI stream_files must support owned tensors for vLLM's no-clone path"
        )


def main():
    import decord
    import torch

    assert decord.__version__ == "0.6.0"
    assert version("decord") == "0.6.0+kaito.1"

    assert version("vllm") == "0.34.0"
    check_runai_streamer()
    assert torch.__version__.split("+")[0] == "2.14.0"
    assert torch.version.cuda == "13.0"
    assert version("lmcache") == "0.5.9+kaito.2"
    for package in (
        "opentelemetry-api",
        "opentelemetry-sdk",
        "opentelemetry-exporter-otlp",
        "opentelemetry-exporter-otlp-proto-common",
        "opentelemetry-exporter-otlp-proto-grpc",
        "opentelemetry-exporter-otlp-proto-http",
        "opentelemetry-proto",
    ):
        assert version(package) == "1.45.2", package
    for package in (
        "opentelemetry-exporter-prometheus",
        "opentelemetry-semantic-conventions",
    ):
        assert version(package) == "0.66b2", package
    assert version("nixl") == "1.5.2+kaito.1"
    assert version("nixl-cu13") == "1.5.2"
    for package in ("nixl-cu12", "nvidia-cuda-runtime-cu12"):
        try:
            distribution(package)
        except PackageNotFoundError:
            pass
        else:
            raise AssertionError(f"Unexpected CUDA 12 runtime package: {package}")
    bnb = distribution("bitsandbytes")
    assert any(str(path).endswith("libbitsandbytes_cuda130.so") for path in bnb.files)

    # Import native extensions after torch to prove its C++/CUDA ABI pairing.
    # No GPU/device allocation is required for these imports.
    for module in ("lmcache.cuda_ops", "lmcache.lmcache_native", "nixl._api"):
        import_module(module)

    from lmcache.v1.common.logging import init_logger
    from lmcache.v1.mp_observability import otel_init
    from opentelemetry import metrics
    from opentelemetry.exporter.otlp.proto.grpc.metric_exporter import (
        OTLPMetricExporter,
    )
    from opentelemetry.exporter.otlp.proto.grpc.trace_exporter import OTLPSpanExporter
    from opentelemetry.sdk._logs import LoggingHandler
    from opentelemetry.sdk.metrics import MeterProvider
    from opentelemetry.sdk.metrics.export import InMemoryMetricReader
    from opentelemetry.sdk.trace import TracerProvider
    from opentelemetry.sdk.trace.export import SimpleSpanProcessor
    from opentelemetry.sdk.trace.export.in_memory_span_exporter import (
        InMemorySpanExporter,
    )
    from prometheus_client import generate_latest
    from prometheus_client.parser import text_string_to_metric_families

    logger = init_logger("kaito.cuda13.compatibility")
    assert any(isinstance(handler, LoggingHandler) for handler in logger.handlers)
    logger.log(logging.INFO, "LMCache OTel logging adapter loaded")

    otel_init.init_otel_metrics(
        start_http_server=False,
        resource_attributes={"service.name": "kaito-build-check"},
    )
    meter = metrics.get_meter("kaito.compatibility")
    meter.create_counter("kaito_compat_counter").add(3)
    meter.create_histogram("kaito_compat_latency").record(0.5)
    otel_init.register_gauge(
        "kaito.compatibility", "kaito_compat_gauge", "compatibility test", lambda: 7
    )

    # Exercise external/native metric merging via LMCache's _receive_metrics hook.
    source_reader = InMemoryMetricReader()
    source_provider = MeterProvider(metric_readers=[source_reader])
    source_provider.get_meter("kaito.native").create_counter(
        "kaito_native_counter"
    ).add(11)
    source_metric = (
        source_reader.get_metrics_data().resource_metrics[0].scope_metrics[0].metrics[0]
    )
    unregister = otel_init.register_metrics_source(lambda: [source_metric])
    scrape = generate_latest().decode()
    samples = {
        sample.name: sample.value
        for family in text_string_to_metric_families(scrape)
        for sample in family.samples
    }
    for name, expected in {
        "kaito_compat_counter_total": 3.0,
        "kaito_compat_gauge": 7.0,
        "kaito_native_counter_total": 11.0,
        "kaito_compat_latency_count": 1.0,
    }.items():
        assert samples[name] == expected, (name, samples)
    unregister()
    source_provider.shutdown()
    metrics.get_meter_provider().shutdown()

    # Instantiate the actual OTLP serializers without a collector/network call.
    OTLPMetricExporter(endpoint="http://127.0.0.1:4317", insecure=True).shutdown()
    OTLPSpanExporter(endpoint="http://127.0.0.1:4317", insecure=True).shutdown()
    exporter = InMemorySpanExporter()
    tracer_provider = TracerProvider()
    tracer_provider.add_span_processor(SimpleSpanProcessor(exporter))
    with tracer_provider.get_tracer("kaito.compatibility").start_as_current_span(
        "check"
    ):
        pass
    assert len(exporter.get_finished_spans()) == 1
    tracer_provider.shutdown()

    root = Path(distribution("lmcache").locate_file("lmcache"))
    connector = root / "integration/vllm/lmcache_mp_connector.py"
    assert "LMCacheMPConnector" in connector.read_text()
    assert any(
        entry.name == "lmcache" for entry in distribution("lmcache").entry_points
    )
    print(
        "CUDA 13 package metadata, RunAI owned tensors, torch ABI version, bitsandbytes payload, and LMCache OTel checks passed"
    )


if __name__ == "__main__":
    main()
