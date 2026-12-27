import React from "react";
import {
  and,
  ControlProps,
  optionIs,
  rankWith,
  uiTypeIs,
} from "@jsonforms/core";
import { withJsonFormsControlProps } from "@jsonforms/react";
import { renderMarkdown } from "./markdown";

export const longTextDisplayTester = rankWith(
  6,
  and(uiTypeIs("Control"), optionIs("readonlyBlock", true))
);

type LongTextDisplayOptions = {
  collapsible?: boolean;
  defaultOpen?: boolean;
  maxHeight?: number | string;
  summary?: string;
  markdown?: boolean;
};

const Component = ({ uischema, data, label, visible }: ControlProps) => {
  if (visible === false) return null;

  const opts = ((uischema && (uischema as any).options) ||
    {}) as LongTextDisplayOptions;
  const text = data == null ? "" : String(data);
  const maxHeight =
    typeof opts.maxHeight === "number" || typeof opts.maxHeight === "string"
      ? opts.maxHeight
      : undefined;
  const useMarkdown = opts.markdown === true;

  const scrollStyle: React.CSSProperties | undefined =
    maxHeight !== undefined ? { maxHeight, overflowY: "auto" } : undefined;

  const body = useMarkdown ? (
    <div
      className="ask-readonly-block markdown-body"
      style={scrollStyle}
      dangerouslySetInnerHTML={{ __html: renderMarkdown(text) }}
    />
  ) : (
    <div className="ask-readonly-block ask-pre-wrap" style={scrollStyle}>
      {text}
    </div>
  );

  if (opts.collapsible) {
    const summaryText = opts.summary ?? label ?? "详情";
    return (
      <details
        className="jsonforms-collapsible-control ask-collapsible"
        open={opts.defaultOpen === true}
      >
        <summary className="ask-collapsible-summary">{summaryText}</summary>
        <div className="ask-collapsible-body">{body}</div>
      </details>
    );
  }

  return (
    <div className="jsonforms-long-text-display control">
      {label ? <div className="ask-field-label">{label}</div> : null}
      {body}
    </div>
  );
};

export const LongTextDisplayRenderer = withJsonFormsControlProps(Component);
