#!/usr/bin/env python3
"""The disruption budgets of the charts, from `helm template` (OPS-11).

Each test renders a chart offline and reads the objects. A budget must
select exactly the pods of its workload: the test compares the budget's
selector with the pod labels of the StatefulSet or the Deployment, so a
budget that selects nothing (or another workload) fails.

  python3 deploy/ci/chart_pdb_test.py      # needs helm and PyYAML
"""

from __future__ import annotations

import subprocess
import unittest
from pathlib import Path

import yaml

CHARTS = Path(__file__).resolve().parents[2] / "deploy" / "charts"
UMBRELLA = CHARTS / "statefs"


def render(chart: Path, *sets: str, expect_fail: bool = False, release: str = "statefs") -> list[dict] | str:
    args = ["helm", "template", release, str(chart), "-n", "statefs"]
    for s in sets:
        args += ["--set", s]
    done = subprocess.run(args, capture_output=True, text=True, timeout=120)
    if expect_fail:
        if done.returncode == 0:
            raise AssertionError(f"the render passed with {sets}")
        return done.stderr
    if done.returncode != 0:
        raise AssertionError(f"helm template failed: {done.stderr}")
    return [d for d in yaml.safe_load_all(done.stdout) if d]


def of_kind(objects: list[dict], kind: str) -> dict[str, dict]:
    return {o["metadata"]["name"]: o for o in objects if o["kind"] == kind}


class Budgets(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        subprocess.run(["helm", "dependency", "build", "--skip-refresh", str(UMBRELLA)],
                       check=True, capture_output=True, timeout=120)

    def assert_budget_selects(self, budget: dict, workload: dict) -> None:
        self.assertEqual(budget["spec"]["selector"], workload["spec"]["selector"])
        pod = workload["spec"]["template"]["metadata"]["labels"]
        for key, value in budget["spec"]["selector"]["matchLabels"].items():
            self.assertEqual(pod.get(key), value, f"the budget {budget['metadata']['name']} misses the pods")
        self.assertNotIn("minAvailable", budget["spec"])

    def test_the_default_release_has_one_budget_per_group_and_one_for_the_directory(self) -> None:
        objects = render(UMBRELLA)
        budgets = of_kind(objects, "PodDisruptionBudget")
        sets = of_kind(objects, "StatefulSet")
        self.assertEqual(set(budgets), {"directory", "group-a"})
        self.assertEqual(budgets["group-a"]["apiVersion"], "policy/v1")
        self.assertEqual(budgets["group-a"]["spec"]["maxUnavailable"], 1)
        self.assertEqual(budgets["directory"]["spec"]["maxUnavailable"], 1)
        self.assert_budget_selects(budgets["group-a"], sets["group-a"])
        self.assert_budget_selects(budgets["directory"], of_kind(objects, "Deployment")["directory"])

    def test_each_group_of_a_list_has_its_own_budget(self) -> None:
        names = ("group-a", "group-b", "group-c", "group-d")
        objects = render(UMBRELLA, *[f"group.groups[{i}].name={n}" for i, n in enumerate(names)],
                         "group.groups[2].disruptionBudget.maxUnavailable=2")
        budgets = of_kind(objects, "PodDisruptionBudget")
        sets = of_kind(objects, "StatefulSet")
        self.assertEqual(set(budgets), {"directory", *names})
        for name in names:
            self.assert_budget_selects(budgets[name], sets[name])
        self.assertEqual(budgets["group-b"]["spec"]["maxUnavailable"], 1)
        self.assertEqual(budgets["group-c"]["spec"]["maxUnavailable"], 2)
        self.assertEqual(budgets["group-d"]["spec"]["maxUnavailable"], 1)

    def test_one_release_per_group_as_in_production(self) -> None:
        # Production installs the group chart four times, one release per group.
        for name in ("group-a", "group-b", "group-c", "group-d"):
            with self.subTest(release=name):
                objects = render(CHARTS / "statefs-group", "clusterToken=t", release=name)
                budgets = of_kind(objects, "PodDisruptionBudget")
                self.assertEqual(set(budgets), {name})
                self.assertEqual(budgets[name]["spec"]["maxUnavailable"], 1)
                self.assert_budget_selects(budgets[name], of_kind(objects, "StatefulSet")[name])

    def test_no_value_is_one(self) -> None:
        for unset in ("disruptionBudget=null", "disruptionBudget.maxUnavailable=null"):
            with self.subTest(chart="statefs-group", unset=unset):
                budgets = of_kind(render(CHARTS / "statefs-group", "clusterToken=t", unset), "PodDisruptionBudget")
                self.assertEqual([b["spec"]["maxUnavailable"] for b in budgets.values()], [1])
            with self.subTest(chart="statefs-directory", unset=unset):
                budgets = of_kind(render(UMBRELLA, f"directory.{unset}", "group.enabled=false"), "PodDisruptionBudget")
                self.assertEqual({n: b["spec"]["maxUnavailable"] for n, b in budgets.items()}, {"directory": 1})

    def test_zero_renders_no_budget(self) -> None:
        objects = render(UMBRELLA, "group.groups[0].name=group-a", "group.groups[1].name=group-b",
                         "group.groups[1].disruptionBudget.maxUnavailable=0")
        self.assertEqual(set(of_kind(objects, "PodDisruptionBudget")), {"directory", "group-a"})
        objects = render(UMBRELLA, "group.disruptionBudget.maxUnavailable=0",
                         "directory.disruptionBudget.maxUnavailable=0")
        self.assertEqual(of_kind(objects, "PodDisruptionBudget"), {})

    def test_the_group_chart_alone_has_its_budget(self) -> None:
        objects = render(CHARTS / "statefs-group", "clusterToken=t")
        budgets = of_kind(objects, "PodDisruptionBudget")
        self.assertEqual(set(budgets), {"statefs"})
        self.assert_budget_selects(budgets["statefs"], of_kind(objects, "StatefulSet")["statefs"])

    def test_a_value_that_is_not_a_whole_number_fails_the_render(self) -> None:
        for chart, key in ((CHARTS / "statefs-group", "disruptionBudget.maxUnavailable"),
                           (CHARTS / "statefs-directory", "disruptionBudget.maxUnavailable")):
            for bad in ("-1", "1.5", "one", "true"):
                with self.subTest(chart=chart.name, bad=bad):
                    extra = ["clusterToken=t"] if chart.name == "statefs-group" else []
                    err = render(chart, *extra, f"{key}={bad}", expect_fail=True)
                    self.assertIn("disruptionBudget.maxUnavailable", err)


if __name__ == "__main__":
    unittest.main()
