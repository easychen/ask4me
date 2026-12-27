import React from "react";
import {
  and,
  LabelElement,
  optionIs,
  or,
  rankWith,
  Tester,
  uiTypeIs,
} from "@jsonforms/core";
import { withJsonFormsLayoutProps } from "@jsonforms/react";
import { renderMarkdown } from "./markdown";

const hasMaxHeight: Tester = (uischema: any) =>
  !!uischema &&
  !!uischema.options &&
  (typeof uischema.options.maxHeight === "number" ||
    typeof uischema.options.maxHeight === "string");

export const longLabelTester = rankWith(
  5,
  and(
    uiTypeIs("Label"),
    or(
      optionIs("collapsible", true),
      optionIs("markdown", true),
      hasMaxHeight
    )
  )
);

type LongLabelOptions = {
  collapsible?: boolean;
  defaultOpen?: boolean;
  maxHeight?: number | string;
  summary?: string;
  markdown?: boolean;
};

const Component = ({ uischema, visible }: any) => {
  if (visible === false) return null;

  const label = uischema as LabelElement;
  const opts = (label.options || {}) as LongLabelOptions;
  const text = label.text ?? "";
  const maxHeight =
    typeof opts.maxHeight === "number" || typeof opts.maxHeight === "string"
      ? opts.maxHeight
      : undefined;

  const useMarkdown = opts.markdown === true;
  const scrollStyle: React.CSSProperties | undefined =
    maxHeight !== undefined ? { maxHeight, overflowY: "auto" } : undefined;

  const renderBody = () => {
    if (useMarkdown) {
      return (
        <div
          className="jsonforms-long-label ask-long-label markdown-body"
          style={scrollStyle}
          dangerouslySetInnerHTML={{ __html: renderMarkdown(text) }}
        />
      );
    }
    return (
      <div
        className="jsonforms-long-label ask-long-label ask-pre-wrap"
        style={scrollStyle}
      >
        {text}
      </div>
    );
  };

  if (opts.collapsible) {
    const summaryText = opts.summary ?? "详情";
    return (
      <details
        className="jsonforms-collapsible-label ask-collapsible"
        open={opts.defaultOpen === true}
      >
        <summary className="ask-collapsible-summary">{summaryText}</summary>
        <div className="ask-collapsible-body">{renderBody()}</div>
      </details>
    );
  }

  return <div className="ask-label-card">{renderBody()}</div>;
};

export const LongLabelRenderer = withJsonFormsLayoutProps(Component);
