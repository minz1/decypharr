import { byId } from "#ui/lib/common/dom";
import type { RunModalView } from "#ui/lib/repair/types";

const runModalView = (doc: Document): RunModalView => ({
  modal: byId("runRepairModal", HTMLDialogElement, doc),
  protocolAll: byId("runProtocolAll", HTMLInputElement, doc),
  protocols: [...doc.querySelectorAll<HTMLInputElement>('input[name="runProtocol"]')],
  submit: byId("runRepairSubmitBtn", HTMLButtonElement, doc),
});

const chosenProtocol = (view: RunModalView): string => view.protocols.find((input) => input.checked)?.value ?? "all";

export { chosenProtocol, runModalView };
