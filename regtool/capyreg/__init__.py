"""capy2api 注册机。

把 Capy 的 Clerk 注册流程自动化，产出可用的 __client cookie，
直接喂给 capy2api 网关的账号池。

用法见 README 或 `python -m capyreg --help`。
"""

__version__ = "1.0.0"

from .config import Config, RegisteredAccount, Result, Stage
from .registrar import Registrar, doctor

__all__ = ["Config", "RegisteredAccount", "Result", "Stage", "Registrar", "doctor"]
