from __future__ import annotations

import os
import platform
import shutil
import subprocess
from importlib.util import find_spec
from dataclasses import asdict, dataclass


@dataclass
class AcceleratorInfo:
    kind: str
    available: bool
    name: str = ""
    reason: str = ""


def _cmd_available(name: str) -> bool:
    return shutil.which(name) is not None


def _first_line(cmd: list[str], timeout: float = 2.0) -> str:
    try:
        result = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout, check=False)
    except Exception:
        return ""
    output = (result.stdout or result.stderr or "").strip()
    return output.splitlines()[0] if output else ""


def _detect_mps() -> AcceleratorInfo:
    if platform.system().lower() != "darwin":
        return AcceleratorInfo(kind="mps", available=False, reason="not running on macOS")
    if platform.machine().lower() not in {"arm64", "aarch64"}:
        return AcceleratorInfo(kind="mps", available=False, reason="not running on Apple Silicon")
    try:
        import torch  # type: ignore

        available = bool(getattr(torch.backends, "mps", None) and torch.backends.mps.is_available())
    except Exception as exc:
        return AcceleratorInfo(kind="mps", available=False, reason=f"torch MPS check failed: {exc!r}")
    return AcceleratorInfo(
        kind="mps",
        available=available,
        name="Apple Metal Performance Shaders" if available else "",
        reason="" if available else "torch MPS backend is not available",
    )


def detect_accelerators() -> dict:
    preferred = os.getenv("NB_ACCELERATOR", "auto").strip().lower()
    allowed_preferences = {"auto", "cpu", "cuda", "rocm", "mps", "npu"}
    if preferred not in allowed_preferences:
        choices = ", ".join(sorted(allowed_preferences))
        raise RuntimeError(f"NB_ACCELERATOR must be one of {choices}")
    accelerators: list[AcceleratorInfo] = []

    cuda_name = ""
    if _cmd_available("nvidia-smi"):
        cuda_name = _first_line([
            "nvidia-smi",
            "--query-gpu=name",
            "--format=csv,noheader",
        ])
    accelerators.append(AcceleratorInfo(
        kind="cuda",
        available=bool(cuda_name),
        name=cuda_name,
        reason="" if cuda_name else "nvidia-smi not found or no CUDA GPU visible",
    ))

    rocm_name = ""
    if _cmd_available("rocminfo"):
        rocm_name = _first_line(["rocminfo"])
    accelerators.append(AcceleratorInfo(
        kind="rocm",
        available=bool(rocm_name),
        name=rocm_name[:120],
        reason="" if rocm_name else "rocminfo not found or no ROCm device visible",
    ))

    accelerators.append(_detect_mps())

    npu_name = ""
    for cmd in ("vainfo", "npu-smi", "xpu-smi"):
        if _cmd_available(cmd):
            npu_name = _first_line([cmd])
            if npu_name:
                break
    accelerators.append(AcceleratorInfo(
        kind="npu",
        available=bool(npu_name),
        name=npu_name[:120],
        reason="" if npu_name else "no known NPU command detected",
    ))

    selected = "cpu"
    if preferred != "cpu":
        for item in accelerators:
            if item.available and (preferred in ("auto", item.kind)):
                selected = item.kind
                break

    return {
        "platform": platform.platform(),
        "machine": platform.machine(),
        "preferred": preferred,
        "selected": selected,
        "selected_accelerator": selected,
        "accelerators": [asdict(item) for item in accelerators],
    }


def _module_available(*names: str) -> bool:
    for name in names:
        try:
            if find_spec(name) is not None:
                return True
        except (ImportError, ModuleNotFoundError, ValueError):
            continue
    return False


def _env_enabled(name: str, default: bool = True) -> bool:
    if name not in os.environ:
        return default
    return os.getenv(name, "").strip().lower() not in {
        "", "0", "false", "off", "none", "disabled",
    }


DEPLOYMENT_PROFILES = ("minimal", "standard", "heavy", "complete")

_PROFILE_POLICIES = {
    "minimal": {
        "database_driver": "sqlite",
        "redis": False,
        "graph": False,
        "vector": False,
        "browser": False,
    },
    "standard": {
        "database_driver": "postgres",
        "redis": True,
        "graph": False,
        "vector": False,
        "browser": False,
    },
    "heavy": {
        "database_driver": "postgres",
        "redis": True,
        "graph": True,
        "vector": True,
        "browser": True,
    },
    "complete": {
        "database_driver": "postgres",
        "redis": True,
        "graph": True,
        "vector": True,
        "browser": True,
    },
}


def deployment_profile() -> str:
    profile = os.getenv("APP_PROFILE", "heavy").strip().lower() or "heavy"
    if profile not in DEPLOYMENT_PROFILES:
        choices = ", ".join(DEPLOYMENT_PROFILES)
        raise RuntimeError(f"APP_PROFILE must be one of {choices}")
    return profile


def deployment_feature_enabled(feature: str) -> bool:
    """Return whether a component belongs to the selected published architecture."""
    profile = deployment_profile()
    if feature not in _PROFILE_POLICIES[profile]:
        raise ValueError(f"unknown deployment feature: {feature}")
    return bool(_PROFILE_POLICIES[profile][feature])


def deployment_database_driver() -> str:
    profile = deployment_profile()
    expected = str(_PROFILE_POLICIES[profile]["database_driver"])
    driver = os.getenv("DB_DRIVER", expected).strip().lower() or expected
    if driver == "sqlite3":
        driver = "sqlite"
    if driver != expected:
        raise RuntimeError(
            "DB_DRIVER does not match APP_PROFILE; minimal requires sqlite and "
            "standard/heavy/complete require postgres"
        )
    return driver


def deployment_redis_enabled() -> bool:
    profile = deployment_profile()
    expected = bool(_PROFILE_POLICIES[profile]["redis"])
    raw = os.getenv("REDIS_ENABLED", "").strip().lower()
    if not raw:
        enabled = expected
    elif raw in {"1", "true", "yes", "on"}:
        enabled = True
    elif raw in {"0", "false", "no", "off"}:
        enabled = False
    else:
        raise RuntimeError("REDIS_ENABLED must be a boolean")
    if enabled != expected:
        raise RuntimeError(
            "REDIS_ENABLED does not match APP_PROFILE; minimal disables Redis "
            "and standard/heavy/complete require Redis"
        )
    return enabled


def detect_runtime_capabilities() -> dict:
    """Report packaged and configured features without making network calls."""
    result = detect_accelerators()
    profile = deployment_profile()
    policy = _PROFILE_POLICIES[profile]
    db_driver = deployment_database_driver()
    redis_configured = deployment_redis_enabled()
    graph_packaged = _module_available("neo4j") and _module_available("graphiti_core")
    vector_packaged = _module_available("qdrant_client") and _module_available("sentence_transformers")
    browser_packaged = _module_available("playwright") and _module_available("camoufox")

    # The profile is the architecture contract. Environment URLs can point to
    # an unavailable service, but they must not silently turn standard/minimal
    # into an undocumented fifth topology.
    graph_enabled = policy["graph"] and graph_packaged and _env_enabled("NEO4J_URI")
    vector_enabled = policy["vector"] and vector_packaged and _env_enabled("QDRANT_URL")
    redis_enabled = policy["redis"] and _module_available("redis") and redis_configured and _env_enabled("REDIS_URL")
    browser_enabled = policy["browser"] and browser_packaged

    quality_features = [
        "durable_relational_memory",
        "layered_context_compression",
        "reference_style_analysis",
        "iterative_quality_review",
    ]
    if graph_enabled:
        quality_features.append("graph_relationship_paths")
    if vector_enabled:
        quality_features.extend(["semantic_history_retrieval", "semantic_style_retrieval"])

    if graph_enabled and vector_enabled:
        quality_tier = "full"
    elif graph_enabled or vector_enabled:
        quality_tier = "enhanced"
    else:
        quality_tier = "core"

    result.update({
        "profile": profile,
        "architecture": {
            "id": profile,
            "database_driver": policy["database_driver"],
            "redis_expected": policy["redis"],
            "graph_expected": policy["graph"],
            "vector_expected": policy["vector"],
            "browser_expected": policy["browser"],
        },
        "database": {
            "driver": db_driver,
            "available": db_driver in {"sqlite", "sqlite3"} or _module_available("psycopg2"),
        },
        "services": {
            "redis": {"packaged": _module_available("redis"), "enabled": redis_enabled},
            "neo4j": {"packaged": graph_packaged, "enabled": graph_enabled},
            "qdrant": {"packaged": vector_packaged, "enabled": vector_enabled},
            "browser_automation": {"packaged": browser_packaged, "enabled": browser_enabled},
        },
        "quality_tier": quality_tier,
        "quality_features": quality_features,
        "quality_component_count": len(quality_features),
    })
    return result
