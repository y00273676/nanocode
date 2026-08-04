PYTHON ?= python3.11
VENV ?= .venv
DEV_STAMP := $(VENV)/.nanocode-dev-installed
RUFF := $(VENV)/bin/ruff
PYRIGHT := $(VENV)/bin/pyright

.PHONY: install-dev fix lint test eval package

$(DEV_STAMP): pyproject.toml
	$(PYTHON) -m venv --clear --upgrade-deps $(VENV)
	$(VENV)/bin/python -m pip install -e ".[dev]"
	touch $(DEV_STAMP)

install-dev: $(DEV_STAMP)

fix: $(DEV_STAMP)
	$(RUFF) check --fix .
	$(RUFF) format .
	$(RUFF) check .
	$(PYRIGHT)

lint: $(DEV_STAMP)
	$(RUFF) format --check .
	$(RUFF) check .
	$(PYRIGHT)

test:
	$(PYTHON) -m unittest discover tests

eval: $(DEV_STAMP)
	$(VENV)/bin/python -m evals

package: $(DEV_STAMP)
	$(VENV)/bin/python -m build
	$(VENV)/bin/python scripts/check_distribution.py dist/*.whl dist/*.tar.gz
