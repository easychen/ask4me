import React from "react";
import {
  and,
  GroupLayout,
  LayoutProps,
  optionIs,
  rankWith,
  uiTypeIs,
} from "@jsonforms/core";
import {
  ResolvedJsonFormsDispatch,
  withJsonFormsLayoutProps,
} from "@jsonforms/react";

export const collapsibleGroupTester = rankWith(
  5,
  and(uiTypeIs("Group"), optionIs("collapsible", true))
);

type CollapsibleOptions = {
  defaultOpen?: boolean;
  maxHeight?: number | string;
};

const Component = ({
  uischema,
  schema,
  path,
  enabled,
  visible,
  renderers,
  cells,
}: LayoutProps) => {
  if (visible === false) return null;

  const layout = uischema as GroupLayout;
  const opts = (layout.options || {}) as CollapsibleOptions;
  const defaultOpen = opts.defaultOpen === true;
  const maxHeight =
    typeof opts.maxHeight === "number" || typeof opts.maxHeight === "string"
      ? opts.maxHeight
      : undefined;

  const contentStyle: React.CSSProperties | undefined =
    maxHeight !== undefined ? { maxHeight, overflowY: "auto" } : undefined;

  return (
    <details className="jsonforms-collapsible-group ask-collapsible" open={defaultOpen}>
      <summary className="ask-collapsible-summary">{layout.label || "更多选项"}</summary>
      <div className="ask-collapsible-body" style={contentStyle}>
        {(layout.elements || []).map((child, idx) => (
          <ResolvedJsonFormsDispatch
            key={`${path || "root"}-collapsible-${idx}`}
            schema={schema}
            uischema={child}
            path={path}
            enabled={enabled}
            renderers={renderers}
            cells={cells}
          />
        ))}
      </div>
    </details>
  );
};

export const CollapsibleGroupRenderer = withJsonFormsLayoutProps(Component);
